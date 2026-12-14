package metrics_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/metrics"
	"github.com/blackbirdworks/huma-middleware/testhelpers/fixtures"
	"github.com/blackbirdworks/huma-middleware/testhelpers/httpserver"
	"github.com/blackbirdworks/huma-middleware/testhelpers/promtest"
)

const (
	// routeX is the pattern the handlers of the rows are routed with.
	routeX   = "GET /x"
	items200 = `code="200",host="example.com",method="GET",url="/items/:id"`
	tea      = "tea"
	maxHost  = 64
	// maxRoutes is how many route labels are kept; a pattern past it is "other".
	maxRoutes = 1024
	hostMark  = "{host}"
	// otherValue is the label value past a limit.
	otherValue = "other"

	durationFamily = "request_duration_seconds"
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

// writing is a routed handler that writes its response with write.
func writing(write func(w http.ResponseWriter)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Pattern = routeX

		write(w)
	})
}

// request is one request that a row sends through the middleware, once or times times.
type request struct {
	handler  http.Handler
	pattern  func(i int) string
	vary     func(req *http.Request, i int)
	method   string
	host     string
	path     string
	body     string
	declared int64
	status   int
	times    int
	panics   bool
	lenient  bool
}

// wireRequest is a request that a real server gets: handle is the handler behind the middleware, flushed gets what
// the flush of the handler returned; drops is a client that goes away after the first flush, else a raw client reads
// the whole answer.
type wireRequest struct {
	handle func(w http.ResponseWriter, r *http.Request, flushed chan<- error)
	path   string
	method string
	// h2 serves TLS with HTTP/2 and sends the request through its client.
	h2    bool
	drops bool
}

// hist is what the histograms observed: the count, the sum of the durations, of the response sizes and of the
// request sizes.
type hist struct {
	count    uint64
	duration float64
	response float64
	request  float64
}

// outcome is what a row produces. series is compared only when the row names it, else the number of distinct series
// and the total of the counts are.
type outcome struct {
	series     map[string]int
	hist       *hist
	err        string
	exposition string
	// gatherFault is the first thing a gatherer that ran during the traffic of the row found wrong: an error, or a
	// total of requests that went down.
	gatherFault string
	families    []string
	distinct    int
	total       int
	// labelValues is how many values the label of the row has (other included), labelOther how many requests got
	// "other" for it.
	labelValues int
	labelOther  int
	built       bool
	retried     bool
}

// row is a middleware that is built, the requests it gets and what it produced.
type row struct {
	registerer func() prometheus.Registerer
	wire       *wireRequest
	// warm are requests sent one after the other before the workers start.
	warm []request
	// label is the label whose values the outcome counts (labelValues, labelOther).
	label    string
	opts     []metrics.Option
	requests []request
	name     string
	fixture  string
	want     outcome
	workers  int
	// step is how far the clock of the row moves on each read (zero: one second); a negative step is a clock that goes
	// backwards.
	step  time.Duration
	held  bool
	twice bool
	// gathering runs a gatherer that loops while the workers send.
	gathering bool
}

// seriesRow is a request and the series it makes.
func seriesRow(name string, rq request, series map[string]int) row {
	return row{name: name, requests: []request{rq}, want: outcome{built: true, series: series}}
}

// seriesRowOpts is [seriesRow] for a middleware that is given options.
func seriesRowOpts(name string, rq request, series map[string]int, opts ...metrics.Option) row {
	return row{name: name, opts: opts, requests: []request{rq}, want: outcome{built: true, series: series}}
}

// oneSeries is the series of a served request of GET on the route.
func oneSeries(code, route string) map[string]int {
	return map[string]int{key(code, "example.com", "GET", route): 1}
}

// otherHostURLeries is the series of a refused request: its host is "other".
func otherHostURLeries(code string) map[string]int {
	return map[string]int{key(code, "other", "GET", "/s"): 1}
}

// seriesRows are the requests that make one series each, or none.
func seriesRows() []row {
	status := func(code int) request {
		return request{handler: routed("GET /s", code, ""), path: "/s"}
	}

	return []row{
		seriesRow("routed", request{handler: routed("GET /items/{id}", http.StatusOK, tea), path: items42},
			map[string]int{items200: 1}),
		seriesRow("no status written is a 200", request{handler: routed("GET /items/{id}", 0, ""), path: items42},
			map[string]int{items200: 1}),
		seriesRow("a refused status without a label of its own",
			request{handler: routed("GET /items/{id}", http.StatusTeapot, tea), path: items42},
			map[string]int{key("418", "other", "GET", "/items/:id"): 1}),
		seriesRow(
			"no route, a served path is unmatched",
			request{handler: routed("/", http.StatusOK, tea), path: nowhere},
			map[string]int{key("200", "example.com", "GET", metrics.UnmatchedLabel): 1},
		),
		seriesRow("no route, a refused path is unmatched",
			request{handler: routed("/", http.StatusNotFound, ""), path: nowhere},
			map[string]int{key("404", "other", "GET", metrics.UnmatchedLabel): 1}),
		seriesRowOpts("no route, a served path, labelled by path",
			request{handler: routed("/", http.StatusOK, tea), path: nowhere},
			map[string]int{key("200", "example.com", "GET", "/nowhere"): 1}, metrics.WithUnmatchedPaths()),
		seriesRowOpts("no route, a refused path is other, labelled by path",
			request{handler: routed("/", http.StatusNotFound, ""), path: nowhere},
			map[string]int{key("404", "other", "GET", "other"): 1}, metrics.WithUnmatchedPaths()),
		seriesRowOpts("a path that is not utf-8 is repaired, labelled by path",
			request{handler: routed("/", http.StatusOK, ""), path: "/%ff"},
			map[string]int{key("200", "example.com", "GET", "/\uFFFD"): 1}, metrics.WithUnmatchedPaths()),
		seriesRowOpts("a path too long is other, labelled by path",
			request{handler: routed("/", http.StatusOK, ""), path: "/" + strings.Repeat("p", 256)},
			map[string]int{key("200", "example.com", "GET", "other"): 1}, metrics.WithUnmatchedPaths()),
		seriesRow("a path too long is unmatched",
			request{handler: routed("/", http.StatusOK, ""), path: "/" + strings.Repeat("p", 256)},
			map[string]int{key("200", "example.com", "GET", metrics.UnmatchedLabel): 1}),
		seriesRow(
			"a pattern that names no route is unmatched",
			request{handler: routed("", http.StatusOK, ""), path: "/a"},
			map[string]int{key("200", "example.com", "GET", metrics.UnmatchedLabel): 1},
		),
		seriesRow("a method the client made up",
			request{handler: routed("/", http.StatusOK, ""), method: brewMethod, path: "/x"},
			map[string]int{key("200", "example.com", "other", metrics.UnmatchedLabel): 1}),
		seriesRow("an invalid host is repaired",
			request{handler: routed("GET /items/{id}", http.StatusOK, ""), path: item1, host: "\xff.example"},
			map[string]int{key("200", "\uFFFD.example", "GET", "/items/:id"): 1}),
		seriesRow("a host too long is other",
			request{handler: routed("GET /items/{id}", http.StatusOK, ""), path: item1, host: strings.Repeat("h", 257)},
			map[string]int{key("200", "other", "GET", "/items/:id"): 1}),
		seriesRow("a tab after the method",
			request{handler: routed("GET\t/items/{id}", http.StatusOK, tea), path: items42},
			map[string]int{items200: 1}),
		seriesRow("several spaces after the method",
			request{handler: routed("GET  /items/{id}", http.StatusOK, tea), path: items42},
			map[string]int{items200: 1}),
		seriesRow("a panic before the response started is not counted",
			request{handler: abort(func(http.ResponseWriter) {}), path: abortURL, panics: true}, map[string]int{}),
		seriesRow("a panic after the status is counted with it",
			request{
				handler: abort(func(w http.ResponseWriter) { w.WriteHeader(http.StatusAccepted) }), path: abortURL,
				panics: true,
			},
			map[string]int{key("202", "example.com", "GET", "/abort"): 1}),
		seriesRow("a panic after a body is counted as a 200",
			request{
				handler: abort(func(w http.ResponseWriter) { _, _ = io.WriteString(w, "part") }), path: abortURL,
				panics: true,
			},
			map[string]int{key("200", "example.com", "GET", "/abort"): 1}),
		seriesRow("an early hint is not the status",
			request{
				handler: abort(func(w http.ResponseWriter) { w.WriteHeader(http.StatusEarlyHints) }), path: abortURL,
				panics: true,
			},
			map[string]int{}),
		seriesRow("a code of 999 has its label", request{handler: routed("GET /s", 999, ""), path: "/s", lenient: true},
			map[string]int{key("999", "other", "GET", "/s"): 1}),
		seriesRow("a code above 999 is other", request{handler: routed("GET /s", 1000, ""), path: "/s", lenient: true},
			map[string]int{key("other", "other", "GET", "/s"): 1}),
		seriesRow("a code below 100 is other", request{handler: routed("GET /s", 99, ""), path: "/s", lenient: true},
			map[string]int{key("other", "example.com", "GET", "/s"): 1}),
		seriesRow("204", status(http.StatusNoContent), oneSeries("204", "/s")),
		seriesRow("304", status(http.StatusNotModified), oneSeries("304", "/s")),
		seriesRow("400", status(http.StatusBadRequest), otherHostURLeries("400")),
		seriesRow("401", status(http.StatusUnauthorized), otherHostURLeries("401")),
		seriesRow("403", status(http.StatusForbidden), otherHostURLeries("403")),
		seriesRow("404", status(http.StatusNotFound), otherHostURLeries("404")),
		seriesRow("413", status(http.StatusRequestEntityTooLarge), otherHostURLeries("413")),
		seriesRow("500", status(http.StatusInternalServerError), otherHostURLeries("500")),
	}
}

// hostRows check the host label: spellings of one host are one series, the port is kept, and with [metrics.WithHosts]
// only the named hosts have a label of their own.
func hostRows() []row {
	at := func(host string) request {
		return request{handler: routed("GET /s", http.StatusOK, ""), path: "/s", host: host}
	}
	one := func(host string) map[string]int {
		return map[string]int{key("200", host, "GET", "/s"): 1}
	}
	hosts := metrics.WithHosts(aExample, "B.Example.:8080")

	return []row{
		{
			name:     "spellings of one host are one series",
			requests: []request{at("Example.COM"), at("example.com"), at("example.com."), at("EXAMPLE.com")},
			want:     outcome{built: true, series: map[string]int{key("200", "example.com", "GET", "/s"): 4}},
		},
		{
			name: "a spelling that is seen again comes from the cache",
			requests: []request{
				{handler: routed("GET /s", http.StatusOK, ""), path: "/s", host: "Example.COM", times: 3},
			},
			want: outcome{built: true, series: map[string]int{key("200", "example.com", "GET", "/s"): 3}},
		},
		seriesRow("the port stays", at("Example.COM.:8080"), one("example.com:8080")),
		seriesRow("another port is another host", at("example.com:9090"), one("example.com:9090")),
		seriesRow(
			"an ipv6 literal is lower-cased in its brackets",
			at("[2001:DB8::A]:8080"),
			one("[2001:db8::a]:8080"),
		),
		seriesRow("an ipv6 literal without a port", at("[::FFFF:1.2.3.4]"), one("[::ffff:1.2.3.4]")),
		seriesRow("only one trailing dot is dropped", at(twoDots), one("example.com.")),
		seriesRow("an invalid host is folded and repaired", at("\xffABC.Example."), one("\uFFFDabc.example")),
		seriesRowOpts("a named host", at("A.Example"), one(aExample), hosts),
		seriesRowOpts(
			"a named host with a port and a trailing dot",
			at("b.example.:8080"),
			one("b.example:8080"),
			hosts,
		),
		seriesRowOpts("another port of a named host is no named host", at("b.example:9090"),
			map[string]int{otherHostURL: 1}, hosts),
		seriesRowOpts("a host that is not named is other", at("evil.example"),
			map[string]int{otherHostURL: 1}, hosts),
		seriesRowOpts("a host that is too long is other", at(strings.Repeat("h", 257)),
			map[string]int{otherHostURL: 1}, hosts),
		seriesRowOpts("a refused request of a named host keeps its label",
			request{handler: routed("GET /s", http.StatusNotFound, ""), path: "/s", host: aExample},
			map[string]int{key("404", "a.example", "GET", "/s"): 1}, hosts),
		{
			name: "no host that is not named takes a slot",
			opts: []metrics.Option{metrics.WithHosts(aExample)},
			requests: []request{
				{
					status: http.StatusOK,
					times:  200,
					vary:   func(req *http.Request, i int) { req.Host = "h" + strconv.Itoa(i) },
				},
				{status: http.StatusOK, host: aExample},
			},
			want: outcome{built: true, series: map[string]int{
				key("200", "other", "GET", "unmatched"):     200,
				key("200", "a.example", "GET", "unmatched"): 1,
			}},
		},
		{
			name: "no hosts",
			opts: []metrics.Option{metrics.WithHosts()},
			want: outcome{err: metrics.ErrHosts.Error() + ": empty list"},
		},
		{
			name: "an empty host",
			opts: []metrics.Option{metrics.WithHosts(aExample, "")},
			want: outcome{err: metrics.ErrHosts.Error() + ": \"\""},
		},
		{
			// the label of every unlisted host: a host of that name could not be told from them
			name: "the fallback label as a host", opts: []metrics.Option{metrics.WithHosts("OTHER.")},
			want: outcome{err: metrics.ErrHosts.Error() + ": \"OTHER.\""},
		},
		{
			name: "the fallback label with a port is a host", opts: []metrics.Option{metrics.WithHosts("other:80")},
			want: outcome{built: true, series: map[string]int{}},
		},
		{
			name: "a host over the cap", opts: []metrics.Option{metrics.WithHosts(strings.Repeat("h", 257))},
			want: outcome{err: metrics.ErrHosts.Error() + ": \"" + strings.Repeat("h", 257) + "\""},
		},
	}
}

// sizeRow is a POST of a body of three bytes whose response is written by write; the sizes are the path, the method,
// the protocol, the host and the declared length of the body.
func sizeRow(name string, write func(w http.ResponseWriter), declared int64, response, requestSize float64) row {
	return row{
		name: name,
		requests: []request{{
			handler: writing(write), method: http.MethodPost, path: "/x", body: "abc", declared: declared,
		}},
		want: outcome{
			built: true, distinct: 1, total: 1,
			hist: &hist{count: 1, duration: 1, response: response, request: requestSize},
		},
	}
}

// sizeRows check what the histograms observe: the duration from the clock, the sizes of the response and request.
func sizeRows() []row {
	const fixed = float64(len("/x") + len("POST") + len("HTTP/1.1") + len("example.com"))

	return []row{
		sizeRow(
			"a declared length that would wrap around",
			func(w http.ResponseWriter) { _, _ = w.Write([]byte("hello")) },
			math.MaxInt64,
			5,
			fixed+float64(math.MaxInt64),
		),
		{
			// a duration is never negative: a clock that goes backwards observes 0, not a sum that shrinks
			name: "a clock that goes backwards", step: -time.Second,
			requests: []request{{status: http.StatusOK, handler: routed(routeX, 0, "")}},
			want: outcome{
				built:    true,
				distinct: 1,
				total:    1,
				hist: &hist{
					count:    1,
					duration: 0,
					response: 0,
					request:  float64(len("/x") + len("GET") + len("HTTP/1.1") + len("example.com")),
				},
			},
		},
		{
			// net/http takes the body that a handler writes to a HEAD request and sends none of it: the client reads no byte
			name: "head answer has no body",
			requests: []request{{
				handler: writing(func(w http.ResponseWriter) { _, _ = w.Write([]byte("hello")) }),
				method:  http.MethodHead, path: "/x", body: "abc",
			}},
			want: outcome{
				built: true, distinct: 1, total: 1,
				hist: &hist{count: 1, duration: 1, response: 0, request: fixed + 3},
			},
		},
		sizeRow("write", func(w http.ResponseWriter) { _, _ = w.Write([]byte("hello")) }, 0, 5, fixed+3),
		sizeRow("write string", func(w http.ResponseWriter) { _, _ = io.WriteString(w, "hello!") }, 0, 6, fixed+3),
		sizeRow("read from", func(w http.ResponseWriter) {
			_, _ = io.Copy(w, struct{ io.Reader }{strings.NewReader("hello!!")})
		}, 0, 7, fixed+3),
	}
}

// registrationRows check that the metrics are registered once, with the registerer given and never another.
func registrationRows() []row {
	return []row{
		{
			name: "one collector conflicts and none stays registered", held: true,
			want: outcome{
				err:      "register prometheus collector: duplicate metrics collector registration attempted",
				families: []string{durationFamily}, retried: true,
			},
		},
		{name: "fresh registry", want: outcome{built: true}},
		{
			name: "registered twice", twice: true,
			want: outcome{err: "register prometheus collector: duplicate metrics collector registration attempted"},
		},
		{
			name:       "no registerer",
			registerer: func() prometheus.Registerer { return nil },
			want:       outcome{err: metrics.ErrNoRegisterer.Error()},
		},
	}
}

// varyHostPath makes every request come from another host and ask for another path.
func varyHostPath(req *http.Request, i int) {
	req.Host = "h" + strconv.Itoa(i)
	req.URL.Path = "/p" + strconv.Itoa(i)
}

// floodMethods are the nine methods of the flood: eight standard ones and one that the client made up.
func floodMethods() []string {
	return []string{
		http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete,
		http.MethodOptions, http.MethodTrace, brewMethod,
	}
}

const (
	// floodMethodBound is the number of method label values the flood can make: the eight standard methods and "other".
	floodMethodBound = 9
	boundHosts       = 100
	boundMethods     = 9
	boundURLs        = 4
)

// boundMux has three routes and a catch-all, all answering 200.
func boundMux() http.Handler {
	mux := http.NewServeMux()
	ok := func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }

	for _, pattern := range []string{"/a", "/b", "/c", "/"} {
		mux.HandleFunc(pattern, ok)
	}

	return mux
}

// redirectMux is a mux with one route that ends with a slash: a request for the path without it is redirected.
func redirectMux() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/a/{x}/", func(http.ResponseWriter, *http.Request) {})

	return mux
}

// floodMatrix is a row: 100 hosts x 100 paths x 9 methods against a catch-all handler that answers 200, which makes
// exactly distinct series.
func floodMatrix(name string, distinct int, opts ...metrics.Option) row {
	const hosts, paths = 100, 100

	return row{
		name: name, opts: opts,
		requests: []request{{
			handler: boundMux(), times: hosts * paths * floodMethodBound,
			vary: func(req *http.Request, i int) {
				req.Host = "h" + strconv.Itoa(i%hosts)
				if i%hosts == 0 {
					req.Host = "A.Example."
				}

				req.URL.Path = "/p" + strconv.Itoa((i/hosts)%paths)
				req.Method = floodMethods()[(i/(hosts*paths))%floodMethodBound]
			},
		}},
		want: outcome{built: true, distinct: distinct, total: hosts * paths * floodMethodBound},
	}
}

// cardinalityRows check that the series that the client can make are bounded: the hosts and the paths of requests
// no route serves, the methods, the patterns and the combinations that are cached.
func cardinalityRows() []row {
	flood := func(name string, rq request, distinct, total int, opts ...metrics.Option) row {
		return row{
			name: name, opts: opts, requests: []request{rq},
			want: outcome{built: true, distinct: distinct, total: total},
		}
	}

	return []row{
		flood("100000 hosts, methods and paths of served requests",
			request{status: http.StatusOK, times: 100_000, vary: varyHostPath}, maxHost+1, 100_000),
		flood(
			"100000 hosts and paths of served requests, labelled by path",
			request{
				status: http.StatusOK,
				times:  100_000,
				vary:   varyHostPath,
			},
			maxHost+1,
			100_000,
			metrics.WithUnmatchedPaths(),
		),
		flood("more spellings of one host than are remembered", request{
			status: http.StatusOK, times: 1000,
			vary: func(req *http.Request, i int) {
				name := []byte("abcdefghij.example")
				for bit := range 10 {
					if i&(1<<bit) != 0 {
						name[bit] -= 'a' - 'A'
					}
				}

				req.Host = string(name)
			},
		}, 1, 1000),
		flood("100000 methods", request{
			status: http.StatusOK,
			times:  100_000,
			vary:   func(req *http.Request, i int) { req.Method = "M" + strconv.Itoa(i) },
		}, 1, 100_000),
		flood("100000 hosts that are not utf-8", request{
			status: http.StatusOK,
			times:  100_000,
			vary:   func(req *http.Request, i int) { req.Host = "\xff" + strconv.Itoa(i) },
		}, maxHost+1, 100_000),
		flood("hosts and paths of served requests",
			request{status: http.StatusOK, times: 1500, vary: varyHostPath}, maxHost+1, 1500),
		flood("hosts and paths of refused requests",
			request{status: http.StatusNotFound, times: 1500, vary: varyHostPath}, 1, 1500),
		flood("more patterns than are kept", request{
			status: http.StatusOK, times: 1500,
			pattern: func(i int) string { return "GET /r" + strconv.Itoa(i) + "/{id}" },
		}, maxRoutes+1, 1500),
		{
			// the redirect of a mux to a path with a slash sets, for a CONNECT request, a pattern made of the client's path
			name: "redirect patterns of a connect request",
			requests: []request{{
				handler: redirectMux(), times: 1500,
				vary: func(req *http.Request, i int) {
					req.Method = http.MethodConnect
					req.URL.Path = "/a/c" + strconv.Itoa(i)
				},
			}},
			want: outcome{built: true, distinct: maxRoutes + 1, total: 1500},
		},
		floodMatrix("flood: 100 hosts x 100 paths x 9 methods, defaults", floodMethodBound*(maxHost+1)),
		floodMatrix("flood: 100 hosts x 100 paths x 9 methods, one named host", floodMethodBound*2,
			metrics.WithHosts(aExample)),
		floodMatrix("flood: 100 hosts x 100 paths x 9 methods, labelled by path",
			floodMethodBound*(maxHost+1)*(maxHost+1), metrics.WithUnmatchedPaths()),
		{
			// the series bound of the package documentation: codes x methods x hosts x urls
			name: "series bound",
			requests: []request{{
				handler: boundMux(), times: boundHosts * boundMethods * boundURLs,
				vary: func(req *http.Request, i int) {
					req.Host = "h" + strconv.Itoa(i%boundHosts)
					req.Method = floodMethods()[(i/boundHosts)%boundMethods]
					req.URL.Path = []string{"/a", "/b", "/c", nowhere}[(i/(boundHosts*boundMethods))%boundURLs]
				},
			}},
			// one code (200) x 9 method values (eight standard, and BREW as "other") x 65 hosts (64 and "other") x
			// 4 urls (three patterns and the unmatched label)
			want: outcome{
				built:    true,
				distinct: 1 * 9 * (maxHost + 1) * 4,
				total:    boundHosts * boundMethods * boundURLs,
			},
		},
		{
			// requests that come at once, over the paths that fill the guards and the caches
			name: "concurrent requests are all counted", workers: 8,
			requests: []request{{
				status: http.StatusOK, times: 100,
				vary: func(req *http.Request, i int) { req.Host = "h" + strconv.Itoa(i%100) },
				pattern: func(i int) string {
					if i%2 == 0 {
						return "GET /items/{id}" // the second request of a route finds its label kept
					}

					return "/"
				},
			}},
			want: outcome{built: true, total: 800},
		},
	}
}

// gatherRows read the registry while the requests are counted.
func gatherRows() []row {
	return []row{
		{
			// the registry is read while requests are counted: no error, and what it reports never goes down
			name: "gather during traffic", workers: 8, gathering: true,
			requests: []request{{
				status: http.StatusOK, times: 100,
				vary:    func(req *http.Request, i int) { req.Host = "h" + strconv.Itoa(i%100) },
				pattern: func(i int) string { return "GET /items/" + strconv.Itoa(i%300) },
			}},
			want: outcome{built: true, total: 800},
		},
	}
}

// raceRows are the bounded sets of label values (the routes, the hosts, the paths of unrouted requests, the spellings
// of a host) at their cap, with requests for the same new value, or for different new values, that start together.
// One request is "other" only when its value holds no slot: a value never holds two slots, and the set never takes
// one more than its cap.
func raceRows() []row {
	const (
		racers = 64
		routes = maxRoutes - 1
		hosts  = maxHost - 1
	)

	indexed := func(prefix string) func(*http.Request, int) {
		return func(req *http.Request, i int) { req.Host = prefix + strconv.Itoa(i) }
	}
	spelled := func(req *http.Request, i int) {
		req.Host = []string{"New.Example", "NEW.EXAMPLE.", "new.example", "nEw.example.", "new.EXAMPLE"}[i%5]
	}
	fill := func(n int, vary func(*http.Request, int)) []request {
		return []request{{status: http.StatusOK, times: n, vary: vary}}
	}
	patterns := make(map[string]int, routes+1)

	for i := range routes {
		patterns[key("200", "example.com", "GET", "/w"+strconv.Itoa(i))] = 1
	}

	fillRoutes := []request{{
		status: http.StatusOK, times: routes,
		pattern: func(i int) string { return "GET /w" + strconv.Itoa(i) },
	}}
	newRoute := func(i int) string { return "GET /new" + strconv.Itoa(i) }
	atOnce := func(vary func(*http.Request, int)) []request { return fill(1, vary) }
	unmatchedPath := func(prefix string) func(*http.Request, int) {
		return func(req *http.Request, i int) { req.URL.Path = prefix + strconv.Itoa(i) }
	}

	same := maps.Clone(patterns)
	same[key("200", "example.com", "GET", "/new")] = racers

	return []row{
		{
			name: "one new route at once at the cap", workers: racers, warm: fillRoutes,
			requests: []request{{status: http.StatusOK, pattern: func(int) string { return "GET /new" }}},
			want:     outcome{built: true, series: same},
		},
		{
			name: "new routes at once at the cap", workers: racers, warm: fillRoutes, label: labelURL,
			requests: []request{{status: http.StatusOK, pattern: newRoute}},
			want:     outcome{built: true, total: routes + racers, labelValues: routes + 2, labelOther: racers - 1},
		},
		{
			name: "one new host at once at the cap", workers: racers, label: labelHost,
			warm:     fill(hosts, indexed("h")),
			requests: atOnce(func(req *http.Request, _ int) { req.Host = "new.example" }),
			want:     outcome{built: true, total: hosts + racers, labelValues: maxHost},
		},
		{
			name: "new hosts at once at the cap", workers: racers, label: labelHost,
			warm: fill(hosts, indexed("h")), requests: atOnce(indexed("n")),
			want: outcome{built: true, total: hosts + racers, labelValues: maxHost + 1, labelOther: racers - 1},
		},
		{
			name: "new hosts at once when the slots are full", workers: racers, label: labelHost,
			warm: fill(maxHost, indexed("h")), requests: atOnce(indexed("n")),
			want: outcome{built: true, total: maxHost + racers, labelValues: maxHost + 1, labelOther: racers},
		},
		{
			// the host holds its slot: the spellings race to be remembered, and one is kept once
			name: "one new spelling of a slot host at once", workers: racers, label: labelHost,
			warm:     fill(hosts, indexed("h")),
			requests: atOnce(func(req *http.Request, _ int) { req.Host = "H3" }),
			want:     outcome{built: true, total: hosts + racers, labelValues: hosts},
		},
		{
			name: "spellings of one new host at once at the cap", workers: racers, label: labelHost,
			warm: fill(hosts, indexed("h")), requests: atOnce(spelled),
			want: outcome{built: true, total: hosts + racers, labelValues: maxHost},
		},
		{
			name:    "one new path at once at the cap",
			workers: racers,
			label:   "url",
			opts:    []metrics.Option{metrics.WithUnmatchedPaths()},
			warm: fill(
				hosts,
				unmatchedPath("/p"),
			),
			requests: atOnce(func(req *http.Request, _ int) { req.URL.Path = "/new" }),
			want:     outcome{built: true, total: hosts + racers, labelValues: maxHost},
		},
		{
			name: "new paths at once at the cap", workers: racers, label: labelURL,
			opts: []metrics.Option{metrics.WithUnmatchedPaths()},
			warm: fill(hosts, unmatchedPath("/p")), requests: atOnce(unmatchedPath("/n")),
			want: outcome{built: true, total: hosts + racers, labelValues: maxHost + 1, labelOther: racers - 1},
		},
	}
}

// fullStateRows are the guard of the host label with every slot taken and every spelling kept, under requests that
// come at once: a mix of the host that holds a slot, a new spelling of it, a new host and a new spelling of a new
// host. Each request is counted once, a slot host keeps its own label, any other host is "other", and nothing else is
// made.
func fullStateRows() []row {
	const (
		workers = 64
		each    = 16
	)

	slotHost := func(n int) string { return "host" + strconv.Itoa(n%maxHost) }
	spellings := []func(string) string{
		strings.ToUpper,
		func(h string) string { return h + "." },
		func(h string) string { return strings.ToUpper(h) + "." },
	}

	// warm: the 64 slots, and three spellings of each (the aliases are full: 4 x 64)
	warm := make([]request, 0, 1+len(spellings))
	warm = append(
		warm,
		request{status: http.StatusOK, times: maxHost, vary: func(req *http.Request, i int) { req.Host = slotHost(i) }},
	)
	for _, spell := range spellings {
		warm = append(
			warm,
			request{
				status: http.StatusOK,
				times:  maxHost,
				vary:   func(req *http.Request, i int) { req.Host = spell(slotHost(i)) },
			},
		)
	}

	// what each request of the mix is, by its index
	hostOf := func(g int) (string, string) {
		switch g % 4 {
		case 0:
			return slotHost(g), slotHost(g)
		case 1:
			return strings.ReplaceAll(slotHost(g), "o", "O"), slotHost(g) // hOst7: a spelling the cache has not seen
		case 2:
			return "new" + strconv.Itoa(g), otherValue
		default:
			return "NEW" + strconv.Itoa(g) + ".", otherValue
		}
	}

	want := map[string]int{}

	for i := range maxHost {
		want[key("200", slotHost(i), "GET", "/x")] = 4 // the warm requests: canonical and three spellings
	}

	for g := range workers * each {
		_, label := hostOf(g)
		want[key("200", label, "GET", "/x")]++
	}

	mix := request{
		status: http.StatusOK, times: each, pattern: func(int) string { return routeX },
		vary: func(req *http.Request, g int) { req.Host, _ = hostOf(g) },
	}

	for i := range warm {
		warm[i].pattern = func(int) string { return routeX }
	}

	named := make([]string, maxHost)
	for i := range named {
		named[i] = slotHost(i)
	}

	return []row{
		{
			name: "a mix of hosts at once when slots and spellings are full", workers: workers, warm: warm,
			requests: []request{mix}, want: outcome{built: true, series: want},
		},
		{
			name:     "a mix of hosts at once with named hosts",
			workers:  workers,
			warm:     warm,
			opts:     []metrics.Option{metrics.WithHosts(named...)},
			requests: []request{mix},
			want:     outcome{built: true, series: want},
		},
	}
}

// wireRows are the answers that need the real writer: a stream that flushes, a hijacked connection, a cut response, and
// a client that goes away. Each is counted once, with the status that was sent.
func wireRows() []row {
	served := func(path string) outcome {
		return outcome{built: true, series: map[string]int{key("200", hostMark, "GET", path): 1}}
	}

	return []row{
		{
			name: "flushed stream",
			wire: &wireRequest{
				path: "/stream",
				handle: func(w http.ResponseWriter, _ *http.Request, _ chan<- error) {
					for range 3 {
						_, _ = io.WriteString(w, "chunk")
						_ = http.NewResponseController(w).Flush()
					}
				},
			},
			want: served("/stream"),
		},
		{
			name: "hijacked connection",
			wire: &wireRequest{
				path: "/hijack",
				handle: func(w http.ResponseWriter, _ *http.Request, _ chan<- error) {
					conn, buffered, err := http.NewResponseController(w).Hijack()
					if err != nil {
						return
					}

					defer func() { _ = conn.Close() }()

					_, _ = buffered.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 4\r\nConnection: close\r\n\r\nraw!")
					_ = buffered.Flush()
				},
			},
			want: served("/hijack"),
		},
		{
			// no status was sent: the connection was handed over, and the panic ends the request
			name: "panic after a hijack",
			wire: &wireRequest{
				path: "/hijack-panic",
				handle: func(w http.ResponseWriter, _ *http.Request, _ chan<- error) {
					conn, buffered, err := http.NewResponseController(w).Hijack()
					if err != nil {
						return
					}

					defer func() { _ = conn.Close() }()

					_, _ = buffered.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 4\r\nConnection: close\r\n\r\nraw!")
					_ = buffered.Flush()

					panic(http.ErrAbortHandler)
				},
			},
			want: outcome{built: true, series: map[string]int{}},
		},
		{
			name: "panic after the headers",
			wire: &wireRequest{
				path: "/cut",
				handle: func(w http.ResponseWriter, _ *http.Request, _ chan<- error) {
					_, _ = io.WriteString(w, "first")
					_ = http.NewResponseController(w).Flush()

					panic(http.ErrAbortHandler)
				},
			},
			want: served("/cut"),
		},
		{
			name: "panic before anything",
			wire: &wireRequest{
				path:   "/boom",
				handle: func(http.ResponseWriter, *http.Request, chan<- error) { panic(http.ErrAbortHandler) },
			},
			want: outcome{built: true, series: map[string]int{}},
		},
		{
			// the client closes the connection in the middle of the response: one count, with the status sent
			name: "client gone",
			wire: &wireRequest{
				path: "/slow", drops: true,
				handle: func(w http.ResponseWriter, r *http.Request, flushed chan<- error) {
					_, _ = io.WriteString(w, "first;")
					flushed <- http.NewResponseController(w).Flush()

					<-r.Context().Done()
					_, _ = io.WriteString(w, strings.Repeat("x", 1<<20))
				},
			},
			want: served("/slow"),
		},
	}
}

// statusWireRows are the answers whose status the real writer decides: a status that net/http refuses, early hints and
// a second status. Each is counted once with the status that was sent, or not at all when nothing was sent.
func statusWireRows() []row {
	return []row{
		{
			// net/http panics for a code outside 100 to 999: nothing was sent, so nothing is counted, and no label is made
			// of the number
			name: "refused status before anything",
			wire: &wireRequest{
				path:   "/refused",
				handle: func(w http.ResponseWriter, _ *http.Request, _ chan<- error) { w.WriteHeader(1000) },
			},
			want: outcome{built: true, series: map[string]int{}},
		},
		{
			name: "refused status zero before anything",
			wire: &wireRequest{
				path:   "/zero",
				handle: func(w http.ResponseWriter, _ *http.Request, _ chan<- error) { w.WriteHeader(0) },
			},
			want: outcome{built: true, series: map[string]int{}},
		},
		{
			name: "early hints then the final status",
			wire: &wireRequest{
				path: "/hints",
				handle: func(w http.ResponseWriter, _ *http.Request, _ chan<- error) {
					w.WriteHeader(http.StatusEarlyHints)
					w.WriteHeader(http.StatusNotFound)
				},
			},
			want: outcome{built: true, series: map[string]int{key("404", other, "GET", "/hints"): 1}},
		},
		{
			name: "the second status is not the one sent",
			wire: &wireRequest{
				path: "/twice",
				handle: func(w http.ResponseWriter, _ *http.Request, _ chan<- error) {
					w.WriteHeader(http.StatusCreated)
					w.WriteHeader(http.StatusInternalServerError)
				},
			},
			want: outcome{built: true, series: map[string]int{key("201", hostMark, "GET", "/twice"): 1}},
		},
	}
}

// h2Rows are the answers over HTTP/2, which has no hijack: a stream is reset where HTTP/1 closes the connection.
// Each is counted once, with the status that was sent.
func h2Rows() []row {
	served := func(code, method, path string) outcome {
		return outcome{built: true, series: map[string]int{key(code, hostMark, method, path): 1}}
	}

	return []row{
		{
			name: "h2 answer",
			wire: &wireRequest{
				h2: true, path: "/h2",
				handle: func(w http.ResponseWriter, _ *http.Request, _ chan<- error) { _, _ = io.WriteString(w, "hi") },
			},
			want: served("200", "GET", "/h2"),
		},
		{
			// the client gets the headers from the flush alone (no byte of the body is written until the stream is reset)
			name: "h2 flush first",
			wire: &wireRequest{
				h2: true, drops: true, path: "/h2flush",
				handle: func(w http.ResponseWriter, r *http.Request, flushed chan<- error) {
					flushed <- http.NewResponseController(w).Flush()

					<-r.Context().Done()
					_, _ = io.WriteString(w, "late")
				},
			},
			want: served("200", "GET", "/h2flush"),
		},
		{
			name: "h2 head",
			wire: &wireRequest{
				h2: true, path: "/h2head", method: http.MethodHead,
				handle: func(w http.ResponseWriter, _ *http.Request, _ chan<- error) { _, _ = io.WriteString(w, "hi") },
			},
			want: served("200", "HEAD", "/h2head"),
		},
		{
			name: "h2 not modified",
			wire: &wireRequest{
				h2:     true,
				path:   "/h2304",
				handle: func(w http.ResponseWriter, _ *http.Request, _ chan<- error) { w.WriteHeader(http.StatusNotModified) },
			},
			want: served("304", "GET", "/h2304"),
		},
		{
			name: "h2 panic after the headers",
			wire: &wireRequest{
				h2: true, path: "/h2cut",
				handle: func(w http.ResponseWriter, _ *http.Request, _ chan<- error) {
					w.WriteHeader(http.StatusAccepted)
					_ = http.NewResponseController(w).Flush()

					panic(http.ErrAbortHandler)
				},
			},
			want: served("202", "GET", "/h2cut"),
		},
		{
			name: "h2 panic before anything",
			wire: &wireRequest{
				h2: true, path: "/h2boom",
				handle: func(http.ResponseWriter, *http.Request, chan<- error) { panic(http.ErrAbortHandler) },
			},
			want: outcome{built: true, series: map[string]int{}},
		},
		{
			// the client resets the stream in the middle of the response: one count, with the status sent
			name: "h2 client reset",
			wire: &wireRequest{
				h2: true, drops: true, path: "/h2slow",
				handle: func(w http.ResponseWriter, r *http.Request, flushed chan<- error) {
					w.WriteHeader(http.StatusCreated)
					_, _ = io.WriteString(w, "first;")
					flushed <- http.NewResponseController(w).Flush()

					<-r.Context().Done()
					_, _ = io.WriteString(w, strings.Repeat("x", 1<<20))
				},
			},
			want: served("201", "GET", "/h2slow"),
		},
		{
			// there is no hijack over HTTP/2: the handler is told so, and the answer it sends instead is the one counted
			name: "h2 no hijack",
			wire: &wireRequest{
				h2: true, path: "/h2hijack",
				handle: func(w http.ResponseWriter, _ *http.Request, _ chan<- error) {
					if _, _, err := http.NewResponseController(w).Hijack(); err != nil {
						w.WriteHeader(http.StatusAccepted)
					}
				},
			},
			want: served("202", "GET", "/h2hijack"),
		},
		{
			// the refused status is a panic that the handler recovers: nothing was sent, so the 500 it writes is the answer
			name: "h2 refused status then 500",
			wire: &wireRequest{h2: true, path: "/h2refused", handle: refusedThen500},
			want: outcome{built: true, series: map[string]int{key("500", other, "GET", "/h2refused"): 1}},
		},
	}
}

// refusedThen500 is a handler that is hurt by a status net/http refuses, and answers 500 as the recovery does.
func refusedThen500(w http.ResponseWriter, _ *http.Request, _ chan<- error) {
	defer func() {
		_ = recover()

		w.WriteHeader(http.StatusInternalServerError)
	}()

	w.WriteHeader(1000)
}

// statusEdgeRows are the statuses that the real writer decides over HTTP/1: the end of the exchange (101), a status
// that is refused and then replaced, a failed write after a valid status and a second status after a body.
func statusEdgeRows() []row {
	return []row{
		{
			// 101 is the final status of the exchange: it is counted, with its own code
			name: "switching protocols",
			wire: &wireRequest{
				path: "/upgrade",
				handle: func(w http.ResponseWriter, _ *http.Request, _ chan<- error) {
					w.WriteHeader(http.StatusSwitchingProtocols)
				},
			},
			want: outcome{built: true, series: map[string]int{key("101", hostMark, "GET", "/upgrade"): 1}},
		},
		{
			name: "refused status then 500",
			wire: &wireRequest{path: "/refused500", handle: refusedThen500},
			want: outcome{built: true, series: map[string]int{key("500", other, "GET", "/refused500"): 1}},
		},
		{
			// a failed write does not change the status that was sent
			name: "failed write after a status",
			wire: &wireRequest{
				path: "/failed", drops: true,
				handle: func(w http.ResponseWriter, r *http.Request, flushed chan<- error) {
					w.WriteHeader(http.StatusCreated)
					flushed <- http.NewResponseController(w).Flush()

					<-r.Context().Done()
					_, _ = io.WriteString(w, strings.Repeat("x", 1<<20))
				},
			},
			want: outcome{built: true, series: map[string]int{key("201", hostMark, "GET", "/failed"): 1}},
		},
		{
			name: "a status after the body is not the one sent",
			wire: &wireRequest{
				path: "/late",
				handle: func(w http.ResponseWriter, _ *http.Request, _ chan<- error) {
					_, _ = io.WriteString(w, "body")
					w.WriteHeader(http.StatusInternalServerError)
				},
			},
			want: outcome{built: true, series: map[string]int{key("200", hostMark, "GET", "/late"): 1}},
		},
	}
}

// TestHandler is the table of what the middleware counts: the series of a request, the sizes, the registration, the
// bounds of the labels, concurrent requests, the requests that need a real server (streams, hijack, aborts, a client
// that goes away) and the output of a known consumer configuration.
func TestHandler(t *testing.T) {
	t.Parallel()

	tests := slices.Concat(
		seriesRows(),
		hostRows(),
		sizeRows(),
		registrationRows(),
		cardinalityRows(),
		raceRows(),
		gatherRows(),
		fullStateRows(),
		wireRows(),
		statusWireRows(),
		h2Rows(),
		statusEdgeRows(),
		goldenRows(),
	)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			want := tt.want
			if tt.fixture != "" {
				want.exposition = fixtures.String(t, tt.fixture)
			}

			assert.Equal(t, want, produce(t, tt))
		})
	}
}

// produce builds the middleware of the row, sends its requests and gathers what the registry holds.
func produce(t *testing.T, tt row) outcome {
	t.Helper()

	reg := prometheus.NewRegistry()

	var registerer prometheus.Registerer = reg
	if tt.registerer != nil {
		registerer = tt.registerer()
	}

	var held *prometheus.HistogramVec

	if tt.held {
		held = holdHistogram(t, reg)
	}

	if tt.twice {
		_, err := metrics.Handler(reg)
		require.NoError(t, err)
	}

	opts := append([]metrics.Option{metrics.WithClock(clockFor(tt))}, tt.opts...)

	mw, err := metrics.Handler(registerer, opts...)

	got := outcome{built: mw != nil}
	if err != nil {
		got.err = err.Error()
	}

	if held != nil {
		got.families = familyNames(t, reg)

		require.True(t, reg.Unregister(held))

		_, err = metrics.Handler(reg)
		got.retried = err == nil
	}

	var host string

	switch {
	case mw != nil && tt.wire != nil:
		host = serveWire(t, mw, tt.wire)
	case mw != nil && tt.gathering:
		got.gatherFault = serveGathering(t, mw, reg, tt)
	case mw != nil:
		serveRequests(t, mw, tt)
	}

	got = gather(t, reg, tt, host, got)
	if tt.workers > 0 {
		// the series that come at once from several goroutines are cut where the guards fill: their number depends on
		// the order of the requests, the total never does
		got.distinct = 0
	}

	return got
}

func clockFor(tt row) func() time.Time {
	if tt.step != 0 {
		return stepClockBy(tt.step)
	}

	if tt.workers > 0 {
		return atomicClock()
	}

	return stepClock()
}

// holdHistogram registers, in reg, a collector that has the name of a collector of the middleware.
func holdHistogram(t *testing.T, reg *prometheus.Registry) *prometheus.HistogramVec {
	t.Helper()

	held := prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    durationFamily,
			Help:    "The HTTP request latencies in seconds.",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"code", "method", "host", "url"},
	)
	require.NoError(t, reg.Register(held))
	held.WithLabelValues("200", "GET", "h", "/").Observe(1)

	return held
}

// familyNames are the names of the metric families that the registry holds.
func familyNames(t *testing.T, reg *prometheus.Registry) []string {
	t.Helper()

	families, err := reg.Gather()
	require.NoError(t, err)

	names := make([]string, 0, len(families))
	for _, f := range families {
		names = append(names, f.GetName())
	}

	return names
}

// key is the key of promtest.Counts for the labels of a request.
func key(code, host, method, url string) string {
	return fmt.Sprintf("code=%q,host=%q,method=%q,url=%q", code, host, method, url)
}

// gather adds to got what the registry holds of the series, the histograms and the text, for what want names.
func gather(t *testing.T, reg *prometheus.Registry, tt row, host string, got outcome) outcome {
	t.Helper()

	want := tt.want

	if !got.built {
		return got
	}

	counts := promtest.Counts(t, reg, reqTotal)

	if want.series != nil {
		got.series = map[string]int{}
		for k, n := range counts {
			got.series[strings.Replace(k, `host="`+host+`",`, `host="`+hostMark+`",`, 1)] = n
		}
	} else {
		got.distinct = len(counts)

		for _, n := range counts {
			got.total += n
		}
	}

	if tt.label != "" {
		values := promtest.CountsByLabel(t, reg, reqTotal, tt.label)
		got.labelValues, got.labelOther = len(values), values[otherValue]
	}

	if want.hist != nil {
		var h hist

		h.duration, h.count = promtest.Histogram(t, reg, durationFamily)
		h.response, _ = promtest.Histogram(t, reg, "response_size_bytes")
		h.request, _ = promtest.Histogram(t, reg, "request_size_bytes")
		got.hist = &h
	}

	if want.exposition != "" {
		got.exposition = promtest.Exposition(t, reg)
	}

	return got
}

// serveRequests sends the requests of the row: one after the other, or from workers goroutines at once.
func serveRequests(t *testing.T, mw metrics.Middleware, tt row) {
	t.Helper()

	for _, rq := range tt.warm {
		for i := range max(rq.times, 1) {
			send(t, mw, rq, i)
		}
	}

	var wg sync.WaitGroup

	// the workers start together: a request that races another for the same new value is what a row is for
	start := make(chan struct{})

	for w := range max(tt.workers, 1) {
		run := func() {
			for _, rq := range tt.requests {
				for i := range max(rq.times, 1) {
					send(t, mw, rq, w*max(rq.times, 1)+i)
				}
			}
		}

		if tt.workers == 0 {
			run()

			continue
		}

		wg.Go(func() {
			<-start
			run()
		})
	}

	close(start)
	wg.Wait()
}

// serveGathering sends the requests of the row while a gatherer reads the registry in a loop, and reports the first
// fault it found: an error of Gather, or a total of requests that is lower than the one it read before.
func serveGathering(t *testing.T, mw metrics.Middleware, reg *prometheus.Registry, tt row) string {
	t.Helper()

	var fault string

	done := make(chan struct{})
	ended := make(chan struct{})

	go func() {
		defer close(ended)

		last := 0.0

		for {
			total, err := requestsCounted(reg)

			switch {
			case err != nil && fault == "":
				fault = err.Error()
			case total < last && fault == "":
				fault = fmt.Sprintf("total went down from %v to %v", last, total)
			}

			last = total

			select {
			case <-done:
				return
			default:
			}
		}
	}()

	serveRequests(t, mw, tt)
	close(done)
	<-ended

	return fault
}

// requestsCounted is the total of the requests_total series that a Gather reports.
func requestsCounted(reg *prometheus.Registry) (float64, error) {
	families, err := reg.Gather()
	total := 0.0

	for _, f := range families {
		if f.GetName() != reqTotal {
			continue
		}

		for _, m := range f.GetMetric() {
			total += m.GetCounter().GetValue()
		}
	}

	return total, err
}

// send sends the i-th copy of the request through the middleware.
func send(t *testing.T, mw metrics.Middleware, rq request, i int) {
	t.Helper()

	method := http.MethodGet
	if rq.method != "" {
		method = rq.method
	}

	var body io.Reader = http.NoBody
	if rq.body != "" {
		body = strings.NewReader(rq.body)
	}

	path := "/x"
	if rq.path != "" {
		path = rq.path
	}

	req := httptest.NewRequestWithContext(t.Context(), method, path, body)
	if rq.host != "" {
		req.Host = rq.host
	}

	if rq.declared != 0 {
		req.ContentLength = rq.declared
	}

	if rq.vary != nil {
		rq.vary(req, i)
	}

	handler := rq.handler
	if handler == nil {
		pattern := "/"
		if rq.pattern != nil {
			pattern = rq.pattern(i)
		}

		handler = routed(pattern, rq.status, "")
	}

	if rq.panics {
		require.PanicsWithValue(t, http.ErrAbortHandler, func() { serve(mw(handler), req) })

		return
	}

	if rq.lenient {
		// a writer that takes any status: the recorder of net/http refuses a code outside 100 to 999
		mw(handler).ServeHTTP(&nullWriter{h: http.Header{}}, req)

		return
	}

	serve(mw(handler), req)
}

// serveWire serves the request from a real server, waits until the chain has ended and returns the address of the
// server (the host of the series).
func serveWire(t *testing.T, mw metrics.Middleware, wr *wireRequest) string {
	t.Helper()

	// the hijacked connection and the aborted one end before the middleware counts: wait for the chain.
	var inflight sync.WaitGroup

	flushed := make(chan error, 1)
	chain := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Pattern = "GET " + wr.path
		wr.handle(w, r, flushed)
	}))
	// a refused status is a panic that the server logs: the log is dropped
	srv := httpserver.StartWith(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inflight.Add(1)
		defer inflight.Done()

		chain.ServeHTTP(w, r)
	}), httpserver.Options{ErrorHandler: slog.DiscardHandler, HTTP2: wr.h2})
	addr := srv.Listener.Addr().String()

	method := http.MethodGet
	if wr.method != "" {
		method = wr.method
	}

	switch {
	case wr.drops && wr.h2:
		dropH2(t, srv, method, wr.path, flushed, &inflight)
	case wr.h2:
		req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+wr.path, http.NoBody)
		require.NoError(t, err)

		// a stream that is reset after its headers: the client sees the headers, or an error for the cut
		if res, derr := srv.Client().Do(req); derr == nil {
			_, _ = io.Copy(io.Discard, res.Body)
			require.NoError(t, res.Body.Close())
		}

		srv.Close() // waits for the handler
	case wr.drops:
		req, err := http.NewRequestWithContext(context.Background(), method, srv.URL+wr.path, http.NoBody)
		require.NoError(t, err)

		res, err := srv.Client().Do(req)
		require.NoError(t, err)
		require.NoError(t, <-flushed)
		require.NoError(t, res.Body.Close())
		srv.CloseClientConnections()
		srv.Close() // waits for the handler
	default:
		conn := httpserver.Raw(t, srv, method+" "+wr.path+" HTTP/1.1\r\nHost: "+addr+"\r\nConnection: close\r\n\r\n")
		_, _ = io.ReadAll(conn)
	}

	inflight.Wait()

	return addr
}

// dropH2 sends the request over HTTP/2 and closes the body once the handler has flushed: the client resets the
// stream, and the handler ends only when it sees the reset (the connection is never closed from here, so a reset that
// did not come is a row that does not end). A flush that failed ends the request from here: no headers would ever
// arrive.
func dropH2(t *testing.T, srv *httptest.Server, method, path string, flushed <-chan error, inflight *sync.WaitGroup) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, method, srv.URL+path, http.NoBody)
	require.NoError(t, err)

	var (
		headers = make(chan error, 1)
		release = make(chan struct{})
		closed  = make(chan error, 1)
	)

	go func() {
		res, derr := srv.Client().Do(req)
		headers <- derr

		if derr != nil {
			closed <- nil

			return
		}

		<-release
		closed <- res.Body.Close() // the reset of the stream
	}()

	flushErr := <-flushed
	if flushErr != nil {
		cancel()
	}

	derr := <-headers

	close(release)
	require.NoError(t, <-closed)
	require.NoError(t, flushErr)
	require.NoError(t, derr)

	inflight.Wait() // the handler ends when it sees the reset
	srv.Close()
}
