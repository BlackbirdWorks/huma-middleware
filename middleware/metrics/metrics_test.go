package metrics_test

import (
	"context"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/metrics"
	"github.com/blackbirdworks/huma-middleware/testhelpers/httpserver"
	"github.com/blackbirdworks/huma-middleware/testhelpers/promtest"
)

const (
	items200 = "code=200,host=example.com,method=GET,url=/items/:id"
	tea      = "tea"
)

// routed makes a handler that the mux would have routed with the pattern.
func routed(pattern string, status int, body string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Pattern = pattern

		if status != 0 {
			w.WriteHeader(status)
		}

		_, _ = io.WriteString(w, body)
	})
}

// abort is a handler that panics with [http.ErrAbortHandler] after what script did.
func abort(script func(w http.ResponseWriter)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Pattern = "GET /abort"

		script(w)
		panic(http.ErrAbortHandler)
	})
}

// seriesCase is a request, and the series it makes.
type seriesCase struct {
	handler http.Handler
	want    map[string]int
	method  string
	host    string
	path    string
	name    string
	panics  bool
}

// baseSeriesCases are the requests that make one series each, or none.
func baseSeriesCases() []seriesCase {
	return []seriesCase{
		{
			name: "routed", handler: routed("GET /items/{id}", http.StatusOK, tea), path: items42,
			want: map[string]int{items200: 1},
		},
		{
			name: "no status written is a 200", handler: routed("GET /items/{id}", 0, ""), path: items42,
			want: map[string]int{items200: 1},
		},
		{
			name:    "a refused status without a label of its own",
			handler: routed("GET /items/{id}", http.StatusTeapot, tea),
			path:    items42,
			want:    map[string]int{"code=418,host=other,method=GET,url=/items/:id": 1},
		},
		{
			name: "no route, a served path", handler: routed("/", http.StatusOK, tea), path: "/nowhere",
			want: map[string]int{"code=200,host=example.com,method=GET,url=/nowhere": 1},
		},
		{
			name: "no route, a refused path is other", handler: routed("/", http.StatusNotFound, ""), path: "/nowhere",
			want: map[string]int{"code=404,host=other,method=GET,url=other": 1},
		},
		{
			name: "a method the client made up", handler: routed("/", http.StatusOK, ""), method: "BREW", path: "/x",
			want: map[string]int{"code=200,host=example.com,method=other,url=/x": 1},
		},
		{
			name: "an invalid host is repaired", handler: routed("GET /items/{id}", http.StatusOK, ""),
			path: item1, host: "\xff.example",
			want: map[string]int{"code=200,host=\uFFFD.example,method=GET,url=/items/:id": 1},
		},
		{
			name: "a host too long is other", handler: routed("GET /items/{id}", http.StatusOK, ""),
			path: item1, host: strings.Repeat("h", 257),
			want: map[string]int{"code=200,host=other,method=GET,url=/items/:id": 1},
		},
		{
			name: "a path too long is other", handler: routed("/", http.StatusOK, ""),
			path: "/" + strings.Repeat("p", 256),
			want: map[string]int{"code=200,host=example.com,method=GET,url=other": 1},
		},
		{
			name: "a tab after the method", handler: routed("GET\t/items/{id}", http.StatusOK, tea), path: items42,
			want: map[string]int{items200: 1},
		},
		{
			name:    "several spaces after the method",
			handler: routed("GET  /items/{id}", http.StatusOK, tea),
			path:    items42,
			want:    map[string]int{items200: 1},
		},
		{
			name: "a path that is not utf-8 is repaired", handler: routed("/", http.StatusOK, ""), path: "/%ff",
			want: map[string]int{"code=200,host=example.com,method=GET,url=/�": 1},
		},
		{
			name:    "a panic before the response started is not counted",
			handler: abort(func(http.ResponseWriter) {}), path: abortURL, panics: true, want: map[string]int{},
		},
		{
			name:    "a panic after the status is counted with it",
			handler: abort(func(w http.ResponseWriter) { w.WriteHeader(http.StatusAccepted) }), path: abortURL,
			panics: true, want: map[string]int{"code=202,host=example.com,method=GET,url=/abort": 1},
		},
		{
			name:    "a panic after a body is counted as a 200",
			handler: abort(func(w http.ResponseWriter) { _, _ = io.WriteString(w, "part") }), path: abortURL,
			panics: true, want: map[string]int{"code=200,host=example.com,method=GET,url=/abort": 1},
		},
		{
			name: "an early hint is not the status", handler: abort(func(w http.ResponseWriter) {
				w.WriteHeader(http.StatusEarlyHints)
			}), path: abortURL, panics: true, want: map[string]int{},
		},
	}
}

func runSeries(t *testing.T) {
	t.Helper()

	tests := slices.Concat(baseSeriesCases(), statusCases())

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			reg := prometheus.NewRegistry()
			mw, err := metrics.Handler(reg, metrics.WithClock(stepClock()))
			require.NoError(t, err)

			req := httptest.NewRequestWithContext(t.Context(), cmpMethod(tt.method), tt.path, http.NoBody)
			if tt.host != "" {
				req.Host = tt.host
			}

			if tt.panics {
				require.PanicsWithValue(t, http.ErrAbortHandler, func() { serve(mw(tt.handler), req) })
			} else {
				serve(mw(tt.handler), req)
			}

			assert.Equal(t, tt.want, promtest.Counts(t, reg, reqTotal))
		})
	}
}

// oneSeries is the series of a served request of GET on the route.
func oneSeries(code, route string) map[string]int {
	return map[string]int{"code=" + code + ",host=example.com,method=GET,url=" + route: 1}
}

// refusedSeries is the series of a refused request: its host is "other".
func refusedSeries(code string) map[string]int {
	return map[string]int{"code=" + code + ",host=other,method=GET,url=/s": 1}
}

// statusCases are the requests whose status has a label of its own.
func statusCases() []seriesCase {
	return []seriesCase{
		{name: "204", handler: routed("GET /s", http.StatusNoContent, ""), path: "/s", want: oneSeries("204", "/s")},
		{name: "304", handler: routed("GET /s", http.StatusNotModified, ""), path: "/s", want: oneSeries("304", "/s")},
		{name: "400", handler: routed("GET /s", http.StatusBadRequest, ""), path: "/s", want: refusedSeries("400")},
		{name: "401", handler: routed("GET /s", http.StatusUnauthorized, ""), path: "/s", want: refusedSeries("401")},
		{name: "403", handler: routed("GET /s", http.StatusForbidden, ""), path: "/s", want: refusedSeries("403")},
		{name: "404", handler: routed("GET /s", http.StatusNotFound, ""), path: "/s", want: refusedSeries("404")},
		{
			name:    "413",
			handler: routed("GET /s", http.StatusRequestEntityTooLarge, ""),
			path:    "/s",
			want:    refusedSeries("413"),
		},
		{
			name:    "500",
			handler: routed("GET /s", http.StatusInternalServerError, ""),
			path:    "/s",
			want:    refusedSeries("500"),
		},
	}
}

func cmpMethod(m string) string {
	if m == "" {
		return http.MethodGet
	}

	return m
}

// runSizes checks what the histograms observe: the duration from the clock, the sizes of the response and of
// the request.
func runSizes(t *testing.T) {
	t.Helper()

	tests := []struct {
		write        func(w http.ResponseWriter, body string)
		name         string
		body         string
		wantRespSize float64
		declared     int64
	}{
		{
			name:         "a declared length that would wrap around",
			body:         "hello",
			write:        func(w http.ResponseWriter, b string) { _, _ = w.Write([]byte(b)) },
			wantRespSize: 5,
			declared:     math.MaxInt64,
		},
		{
			name:         "write",
			body:         "hello",
			write:        func(w http.ResponseWriter, b string) { _, _ = w.Write([]byte(b)) },
			wantRespSize: 5,
		},
		{
			name:         "write string",
			body:         "hello!",
			write:        func(w http.ResponseWriter, b string) { _, _ = io.WriteString(w, b) },
			wantRespSize: 6,
		},
		{
			name:         "read from",
			body:         "hello!!",
			write:        func(w http.ResponseWriter, b string) { _, _ = io.Copy(w, struct{ io.Reader }{strings.NewReader(b)}) },
			wantRespSize: 7,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			reg := prometheus.NewRegistry()
			mw, err := metrics.Handler(reg, metrics.WithClock(stepClock()))
			require.NoError(t, err)

			h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				r.Pattern = "GET /x"
				tt.write(w, tt.body)
			}))
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/x", strings.NewReader("abc"))
			if tt.declared != 0 {
				req.ContentLength = tt.declared
			}

			serve(h, req)

			sum, count := promtest.Histogram(t, reg, "request_duration_seconds")
			assert.Equal(t, uint64(1), count)
			assert.InDelta(t, 1.0, sum, 0, "one step of the clock")

			sum, _ = promtest.Histogram(t, reg, "response_size_bytes")
			assert.InDelta(t, tt.wantRespSize, sum, 0)

			// path, method, protocol, host, and the declared length of the body
			sum, _ = promtest.Histogram(t, reg, "request_size_bytes")
			declared := 3.0
			if tt.declared != 0 {
				declared = float64(tt.declared)
			}

			assert.InDelta(t, float64(len("/x")+len("POST")+len("HTTP/1.1")+len("example.com"))+declared, sum, 0)
		})
	}
}

// runRegistration checks that the metrics are registered once, with the registerer given and never another.
func runRegistration(t *testing.T) {
	t.Helper()

	tests := []struct {
		wantErr     error
		reg         func() prometheus.Registerer
		name        string
		preRegister bool
		wantAny     bool
		conflict    bool
	}{
		{
			name: "one collector conflicts and none stays registered",
			reg:  func() prometheus.Registerer { return prometheus.NewRegistry() }, conflict: true,
		},
		{name: "fresh registry", reg: func() prometheus.Registerer { return prometheus.NewRegistry() }},
		{
			name:        "registered twice",
			reg:         func() prometheus.Registerer { return prometheus.NewRegistry() },
			preRegister: true,
			wantAny:     true,
		},
		{name: "no registerer", reg: func() prometheus.Registerer { return nil }, wantErr: metrics.ErrNoRegisterer},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			reg := tt.reg()
			if tt.conflict {
				own := prometheus.NewRegistry()
				held := prometheus.NewHistogramVec(
					prometheus.HistogramOpts{
						Name:    "request_duration_seconds",
						Help:    "The HTTP request latencies in seconds.",
						Buckets: prometheus.DefBuckets,
					},
					[]string{"code", "method", "host", "url"},
				)
				require.NoError(t, own.Register(held))

				_, err := metrics.Handler(own)
				require.Error(t, err)

				// only the collector of the caller is left, and a retry works once it is gone
				held.WithLabelValues("200", "GET", "h", "/").Observe(1)
				assert.Equal(t, 1, strings.Count(promtest.Exposition(t, own), "request_duration_seconds{"))
				assert.Equal(t, 0, strings.Count(promtest.Exposition(t, own), "requests_total"))
				assert.True(t, own.Unregister(held))

				_, err = metrics.Handler(own)
				require.NoError(t, err)

				return
			}

			if tt.preRegister {
				_, err := metrics.Handler(reg)
				require.NoError(t, err)
			}

			mw, err := metrics.Handler(reg)

			switch {
			case tt.wantErr != nil:
				require.ErrorIs(t, err, tt.wantErr)
				assert.Nil(t, mw)
			case tt.wantAny:
				var already prometheus.AlreadyRegisteredError

				require.ErrorAs(t, err, &already)
				assert.Nil(t, mw)
			default:
				require.NoError(t, err)
				assert.NotNil(t, mw)
			}
		})
	}
}

// runCardinality checks that the series that the client can make are bounded: the hosts and the paths of
// requests no route serves, the methods, the patterns and the combinations that are cached.
func runCardinality(t *testing.T) {
	t.Helper()

	const (
		maxHost = 64
	)

	tests := []struct {
		vary       func(req *http.Request, i int)
		pattern    func(i int) string
		name       string
		status     int
		flood      int
		wantSeries int
		wantTotal  int
	}{
		{
			name: "100000 hosts, methods and paths of served requests", status: http.StatusOK, flood: 100_000,
			wantSeries: maxHost + 1, wantTotal: 100_000,
			vary: func(req *http.Request, i int) {
				req.Host = "h" + strconv.Itoa(i)
				req.URL.Path = "/p" + strconv.Itoa(i)
			},
		},
		{
			name: "100000 methods", status: http.StatusOK, flood: 100_000, wantSeries: 1, wantTotal: 100_000,
			vary: func(req *http.Request, i int) { req.Method = "M" + strconv.Itoa(i) },
		},
		{
			name: "100000 hosts that are not utf-8", status: http.StatusOK, flood: 100_000, wantSeries: maxHost + 1,
			wantTotal: 100_000,
			vary:      func(req *http.Request, i int) { req.Host = "\xff" + strconv.Itoa(i) },
		},
		{
			name:       "hosts and paths of served requests",
			status:     http.StatusOK,
			flood:      1500,
			wantSeries: maxHost + 1,
			wantTotal:  1500,
			vary: func(req *http.Request, i int) {
				req.Host = "h" + strconv.Itoa(i)
				req.URL.Path = "/p" + strconv.Itoa(i)
			},
		},
		{
			name: "hosts and paths of refused requests", status: http.StatusNotFound, flood: 1500, wantSeries: 1,
			wantTotal: 1500,
			vary: func(req *http.Request, i int) {
				req.Host = "h" + strconv.Itoa(i)
				req.URL.Path = "/p" + strconv.Itoa(i)
			},
		},
		{
			name: "more patterns than are kept", status: http.StatusOK, flood: 1500, wantSeries: 1500, wantTotal: 1500,
			pattern: func(i int) string { return "GET /r" + strconv.Itoa(i) + "/{id}" },
			vary:    func(*http.Request, int) {},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			reg := prometheus.NewRegistry()
			mw, err := metrics.Handler(reg, metrics.WithClock(stepClock()))
			require.NoError(t, err)

			for i := range tt.flood {
				pattern := "/"
				if tt.pattern != nil {
					pattern = tt.pattern(i)
				}

				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/x", http.NoBody)
				tt.vary(req, i)
				serve(mw(routed(pattern, tt.status, "")), req)
			}

			got := promtest.Counts(t, reg, reqTotal)
			total := 0

			for _, n := range got {
				total += n
			}

			assert.LessOrEqual(t, len(got), tt.wantSeries)
			assert.Equal(t, tt.wantTotal, total, "every request is counted once")
		})
	}
}

// runConcurrent counts requests that come at once, over the paths that fill the guards and the caches: under
// the race detector, and with nothing lost.
func runConcurrent(t *testing.T) {
	t.Helper()

	const (
		workers = 8
		each    = 100
	)

	reg := prometheus.NewRegistry()
	mw, err := metrics.Handler(reg, metrics.WithClock(atomicClock()))
	require.NoError(t, err)

	var wg sync.WaitGroup

	for w := range workers {
		wg.Go(func() {
			for i := range each {
				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/x", http.NoBody)
				req.Host = "h" + strconv.Itoa((w*each+i)%100)
				pattern := "/"
				if i%2 == 0 {
					pattern = "GET /items/{id}" // the second request of a route finds its label kept
				}

				serve(mw(routed(pattern, http.StatusOK, "")), req)
			}
		})
	}

	wg.Wait()

	total := 0
	for _, n := range promtest.Counts(t, reg, reqTotal) {
		total += n
	}

	assert.Equal(t, workers*each, total)
}

// runServer serves from a real server the answers that need the real writer: a stream that flushes, a
// hijacked connection, a body copied from a file-like reader, and a client that goes away. Each is counted once, with
// the status that was sent.
func runServer(t *testing.T) {
	t.Helper()

	tests := []struct {
		handle func(w http.ResponseWriter, r *http.Request, done chan<- struct{})
		client func(t *testing.T, conn net.Conn)
		name   string
		path   string
		want   string
	}{
		{
			name: "flushed stream", path: "/stream", want: "code=200,host=%s,method=GET,url=/stream",
			handle: func(w http.ResponseWriter, _ *http.Request, _ chan<- struct{}) {
				for range 3 {
					_, _ = io.WriteString(w, "chunk")
					_ = http.NewResponseController(w).Flush()
				}
			},
		},
		{
			name: "hijacked connection", path: "/hijack", want: "code=200,host=%s,method=GET,url=/hijack",
			handle: func(w http.ResponseWriter, _ *http.Request, _ chan<- struct{}) {
				conn, buffered, err := http.NewResponseController(w).Hijack()
				if err != nil {
					return
				}

				defer func() { _ = conn.Close() }()

				_, _ = buffered.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 4\r\nConnection: close\r\n\r\nraw!")
				_ = buffered.Flush()
			},
		},
		{
			name: "panic after the headers", path: "/cut", want: "code=200,host=%s,method=GET,url=/cut",
			handle: func(w http.ResponseWriter, _ *http.Request, _ chan<- struct{}) {
				_, _ = io.WriteString(w, "first")
				_ = http.NewResponseController(w).Flush()

				panic(http.ErrAbortHandler)
			},
		},
		{
			name: "panic before anything", path: "/boom", want: "",
			handle: func(http.ResponseWriter, *http.Request, chan<- struct{}) { panic(http.ErrAbortHandler) },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			reg := prometheus.NewRegistry()
			mw, err := metrics.Handler(reg, metrics.WithClock(stepClock()))
			require.NoError(t, err)

			// the hijacked connection and the aborted one end before the middleware counts: wait for the chain.
			var inflight sync.WaitGroup

			chain := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				r.Pattern = "GET " + tt.path
				tt.handle(w, r, nil)
			}))
			srv := httpserver.Start(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				inflight.Add(1)
				defer inflight.Done()

				chain.ServeHTTP(w, r)
			}))

			conn := httpserver.Raw(t,
				srv,
				"GET "+tt.path+" HTTP/1.1\r\nHost: "+srv.Listener.Addr().String()+"\r\nConnection: close\r\n\r\n",
			)
			_, _ = io.ReadAll(conn)

			inflight.Wait()

			want := map[string]int{}
			if tt.want != "" {
				want[strings.Replace(tt.want, "%s", srv.Listener.Addr().String(), 1)] = 1
			}

			assert.Equal(t, want, promtest.Counts(t, reg, reqTotal))
		})
	}
}

// runClientGone checks that a client that closes the connection in the middle of the response gives one
// count, with the status that was sent.
func runClientGone(t *testing.T) {
	t.Helper()

	reg := prometheus.NewRegistry()
	mw, err := metrics.Handler(reg, metrics.WithClock(stepClock()))
	require.NoError(t, err)

	gone := make(chan struct{})
	finished := make(chan error, 1)
	chain := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Pattern = "GET /slow"

		_, _ = io.WriteString(w, "first;")
		finished <- http.NewResponseController(w).Flush()

		close(gone)
		<-r.Context().Done()
		_, _ = io.WriteString(w, strings.Repeat("x", 1<<20))
	}))
	srv := httpserver.Start(t, chain)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/slow", http.NoBody)
	require.NoError(t, err)

	res, err := srv.Client().Do(req)
	require.NoError(t, err)
	require.NoError(t, <-finished)
	<-gone
	require.NoError(t, res.Body.Close())
	srv.CloseClientConnections()
	srv.Close() // waits for the handler

	host := strings.TrimPrefix(srv.URL, "http://")
	assert.Equal(
		t,
		map[string]int{"code=200,host=" + host + ",method=GET,url=/slow": 1},
		promtest.Counts(t, reg, reqTotal),
	)
}

// TestHandler is the table of what the middleware counts: the series of a request, the sizes, the registration, the
// bounds of the labels, concurrent requests, and the requests that need a real server (streams, hijack, aborts, a
// client that goes away).
func TestHandler(t *testing.T) {
	t.Parallel()

	tests := []struct {
		run  func(t *testing.T)
		name string
	}{
		{name: "series", run: runSeries},
		{name: "sizes", run: runSizes},
		{name: "registration", run: runRegistration},
		{name: "cardinality", run: runCardinality},
		{name: "concurrent", run: runConcurrent},
		{name: "server", run: runServer},
		{name: "client gone", run: runClientGone},
		{name: "prefixed native histograms output", run: runGolden},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.run(t)
		})
	}
}
