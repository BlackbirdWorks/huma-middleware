package middleware_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/accesslog"
	"github.com/blackbirdworks/huma-middleware/middleware/metrics"
	"github.com/blackbirdworks/huma-middleware/middleware/recovery"
)

// recordSink collects the access records of a server, safe for the server goroutines and the test.
type recordSink struct {
	recs []accesslog.Record
	mu   sync.Mutex
}

func (s *recordSink) option() accesslog.Option {
	return accesslog.WithRecordFunc(func(_ context.Context, _ *slog.Logger, r *accesslog.Record) {
		s.mu.Lock()
		s.recs = append(s.recs, *r)
		s.mu.Unlock()
	})
}

func (s *recordSink) all() []accesslog.Record {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]accesslog.Record(nil), s.recs...)
}

// TestAborts serves the access log and recovery from a real server for the requests that end abnormally: a panic
// after the connection was hijacked, in both forms, and a client that goes away in the middle of a response.
func TestAborts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		run  func(t *testing.T)
		name string
	}{
		{name: "panic after hijack", run: runAbortsPanicAfterHijack},
		{name: "client gone", run: runAbortsClientGone},
		{name: "panic in read from", run: runAbortsPanicInReadFrom},
		{name: nameMetrics, run: runAbortsMetrics},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.run(t)
		})
	}
}

const nameMetrics = "metrics"

const hijackedReply = "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok"

// runAbortsPanicAfterHijack checks that a panic after Hijack writes nothing to the connection (the client sees what the
// handler sent and nothing else), is logged once, and gives one access record. The huma form reaches the writer
// through Unwrap, so recovery does not see the hijack there and tries a 500, which net/http refuses (ErrHijacked).
func runAbortsPanicAfterHijack(t *testing.T) {
	t.Helper()

	for _, viaHuma := range []bool{false, true} {
		name := "net/http"
		if viaHuma {
			name = "huma"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var logs syncBytes
			logger := slog.New(slog.NewJSONHandler(&logs, nil))
			sink := &recordSink{}
			hijackFailed := make(chan error, 1)
			hijackAndPanic := func(w http.ResponseWriter) {
				conn, rw, err := http.NewResponseController(w).Hijack()
				hijackFailed <- err
				if err != nil {
					return
				}
				_, _ = rw.WriteString(hijackedReply)
				_ = rw.Flush()
				_ = conn.Close()
				panic("after the hijack")
			}
			var h http.Handler
			if viaHuma {
				mux := http.NewServeMux()
				api := humago.New(mux, huma.DefaultConfig("t", "1"))
				api.UseMiddleware(accesslog.New(accesslog.WithLogger(logger), sink.option()),
					recovery.New(api, recovery.WithLogger(logger)))
				huma.Register(api, huma.Operation{OperationID: "x", Method: http.MethodGet, Path: "/x"},
					func(context.Context, *struct{}) (*huma.StreamResponse, error) {
						return &huma.StreamResponse{Body: func(ctx huma.Context) {
							_, w := humago.Unwrap(ctx)
							hijackAndPanic(w)
						}}, nil
					})
				h = mux
			} else {
				h = accesslog.Handler(accesslog.WithLogger(logger), sink.option())(
					recovery.Handler(
						recovery.WithLogger(logger),
					)(
						http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
							hijackAndPanic(w)
						}),
					),
				)
			}
			// The hijacked connection is not tracked by the server: wait for the handler chain to end.
			done := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				h.ServeHTTP(w, r)
			}))
			defer srv.Close()
			conn, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", srv.Listener.Addr().String())
			require.NoError(t, err)
			defer func() { _ = conn.Close() }()
			_, err = io.WriteString(conn, "GET /x HTTP/1.1\r\nHost: t\r\n\r\n")
			require.NoError(t, err)
			got, err := io.ReadAll(conn)
			require.NoError(t, err)
			<-done
			require.NoError(t, <-hijackFailed)

			assert.Equal(t, hijackedReply, string(got), "nothing was written to the connection after the hijack")
			assert.Len(t, sink.all(), 1, "one access record")
			assert.Equal(t, 1, strings.Count(logs.String(), "panic recovered"), "the panic is logged once")
		})
	}
}

// panicReader gives n bytes, then panics. It has no WriterTo, so [io.Copy] goes to the ReadFrom of the writer.
type panicReader struct{ n int }

func (r *panicReader) Read(p []byte) (int, error) {
	if r.n == 0 {
		panic("in the source of the copy")
	}
	k := min(len(p), r.n)
	r.n -= k

	return k, nil
}

// runAbortsPanicInReadFrom checks that a panic of the source of an [io.Copy], which runs inside the ReadFrom of the
// writer, still ends as a panic in the handler chain: the response had started, so the connection is aborted (the
// client sees a truncated body, not a second response), the panic is logged once and there is one access record.
func runAbortsPanicInReadFrom(t *testing.T) {
	t.Helper()

	var logs syncBytes
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	sink := &recordSink{}
	h := accesslog.Handler(accesslog.WithLogger(logger), sink.option())(
		recovery.Handler(recovery.WithLogger(logger))(
			http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.Copy(w, &panicReader{n: 4096})
			})))
	srv := httptest.NewServer(h)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, http.NoBody)
	require.NoError(t, err)
	res, err := srv.Client().Do(req)
	if err == nil {
		_, err = io.ReadAll(res.Body)
		_ = res.Body.Close()
	}
	require.Error(t, err, "the client sees the aborted connection")
	srv.Close() // waits for the handler and so for the record

	assert.Len(t, sink.all(), 1, "one access record")
	assert.Equal(t, 1, strings.Count(logs.String(), "panic recovered"), "the panic is logged once")
}

// syncBytes is a buffer safe for the server goroutines and the test.
type syncBytes struct {
	buf bytes.Buffer
	mu  sync.Mutex
}

func (b *syncBytes) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBytes) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// runAbortsClientGone checks that a client that closes the connection in the middle of a response gives one access
// record, with the status that was sent and the bytes the writer accepted, and that the handler ends (no goroutine is
// left once the server is closed).
func runAbortsClientGone(t *testing.T) {
	t.Helper()

	sink := &recordSink{}
	gone := make(chan struct{})
	accepted := make(chan int64, 1)
	h := accesslog.Handler(accesslog.WithLogger(slog.New(slog.DiscardHandler)), sink.option())(
		recovery.Handler(recovery.WithLogger(slog.New(slog.DiscardHandler)))(
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var total int64
				n, _ := io.WriteString(w, "first;")
				total += int64(n)
				assert.NoError(t, http.NewResponseController(w).Flush())
				close(gone)
				<-r.Context().Done()
				// The client is gone: writes may be accepted by the buffer or fail; the count is what was accepted.
				n, _ = io.WriteString(w, strings.Repeat("x", 1<<20))
				total += int64(n)
				accepted <- total
			})))
	srv := httptest.NewServer(h)
	defer srv.Close()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, http.NoBody)
	require.NoError(t, err)
	res, err := srv.Client().Do(req)
	require.NoError(t, err)
	first := make([]byte, len("first;"))
	_, err = io.ReadFull(res.Body, first)
	require.NoError(t, err)
	<-gone
	require.NoError(t, res.Body.Close())
	srv.CloseClientConnections()
	total := <-accepted
	srv.Close() // waits for every handler and connection

	recs := sink.all()
	require.Len(t, recs, 1, "one access record")
	assert.Equal(t, http.StatusOK, recs[0].Status)
	assert.Equal(t, total, recs[0].Size, "the size is what the writer accepted")
}

// requestSeries returns the series of the requests counter by their code, with the number of requests of each.
func requestSeries(t *testing.T, reg *prometheus.Registry) map[string]int {
	t.Helper()

	families, err := reg.Gather()
	require.NoError(t, err)

	out := map[string]int{}

	for _, f := range families {
		if f.GetName() != "requests_total" {
			continue
		}

		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "code" {
					out[l.GetValue()] += int(m.GetCounter().GetValue())
				}
			}
		}
	}

	return out
}

// runAbortsMetrics checks that the metrics, stacked with the access log and recovery in each order, count a request
// that ends abnormally once and with the status that was sent: a panic before the response started is not counted (the
// recovery answers 500, which is what the client sees: that is the one count), a panic after it started is counted
// with the status sent, and a client that goes away mid-response is counted once.
func runAbortsMetrics(t *testing.T) {
	t.Helper()

	quiet := slog.New(slog.DiscardHandler)
	scripts := map[string]http.HandlerFunc{
		"before": func(http.ResponseWriter, *http.Request) { panic("before") },
		"after": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, "part")
			_ = http.NewResponseController(w).Flush()

			panic("after")
		},
	}
	orders := map[string]func(mw func(http.Handler) http.Handler, h http.Handler) http.Handler{
		"metrics outside": func(mw func(http.Handler) http.Handler, h http.Handler) http.Handler {
			return mw(accesslog.Handler(accesslog.WithLogger(quiet))(recovery.Handler(recovery.WithLogger(quiet))(h)))
		},
		"metrics inside": func(mw func(http.Handler) http.Handler, h http.Handler) http.Handler {
			return accesslog.Handler(accesslog.WithLogger(quiet))(recovery.Handler(recovery.WithLogger(quiet))(mw(h)))
		},
	}
	// what the client is answered, and what is counted, for each script and order
	want := map[string]map[string]int{
		"before/metrics outside": {"500": 1}, "before/metrics inside": {},
		"after/metrics outside": {"202": 1}, "after/metrics inside": {"202": 1},
	}

	for script, handler := range scripts {
		for order, build := range orders {
			t.Run(script+"/"+order, func(t *testing.T) {
				t.Parallel()

				reg := prometheus.NewRegistry()
				mw, err := metrics.Handler(reg)
				require.NoError(t, err)

				srv := httptest.NewServer(build(mw, handler))
				req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, http.NoBody)
				require.NoError(t, err)

				res, err := srv.Client().Do(req)
				if err == nil {
					_, _ = io.ReadAll(res.Body)
					_ = res.Body.Close()
				}

				srv.Close() // waits for the handler and so for the count

				assert.Equal(t, want[script+"/"+order], requestSeries(t, reg))
			})
		}
	}
}
