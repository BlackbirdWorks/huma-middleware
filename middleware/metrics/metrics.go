// Package metrics counts and times the HTTP requests of a [net/http] server for Prometheus: how many, how long, how
// big the requests and the responses are, by status code, method, host and route.
//
// The route is the pattern of the [http.ServeMux] that served the request, not its path, so the number of series stays
// bounded: the parameters of a pattern are written ":name" and a rest-of-path parameter "*" (see [RoutePattern]). A
// request that no route served has the one `url` value [UnmatchedLabel], whatever its path ([WithUnmatchedPaths] labels
// it by its path instead).
//
// # Internet-facing defaults
//
// Every value that a client can choose is bounded, and the defaults are the safe ones for a server on the public
// internet; the looser behaviour is an option. The `method` is one of the nine standard methods or "other". The `code`
// is the status that the server sent: 100 to 999, any other number is "other". The `url` of a routed request is its
// pattern; of any other request [UnmatchedLabel]. The `host` is folded before it takes a slot (lower case in ASCII, one
// trailing dot dropped, the port kept, so "Example.COM", "example.com" and "example.com." are one host), repaired to
// UTF-8, and over 256 bytes it is "other"; the first 64 distinct hosts of served requests take a slot each (a status
// below 400, a refused request takes none) and the rest are "other". Pass [WithHosts] on an internet-facing server:
// then only the hosts you name get a value, no host that a client sends takes a slot, and the 64 slots can not be
// filled before your real hosts arrive. [WithUnmatchedPaths] gives a request that no route served its path as `url`
// (the first 64 distinct paths of served requests, then "other"): its cost is hosts times paths times methods series.
//
// The series of each of the four metrics are at most: the codes that the server sends, times the methods (10, the nine
// standard ones and "other"), times the hosts (65 by default, 64 and "other"; the number of [WithHosts] plus one),
// times the urls (the registered patterns, at most 1024 (a pattern past that is "other"), plus one for
// [UnmatchedLabel]; with [WithUnmatchedPaths] the patterns plus 65). A histogram has the series of its buckets for each
// of them.
//
// The metrics are registered with the [prometheus.Registerer] that is passed in, never with the default registry. The
// names are `requests_total`, `request_duration_seconds`, `response_size_bytes` and `request_size_bytes`, with the
// namespace and subsystem of [WithNamespace] and [WithSubsystem] in front; the labels are `code`, `method`, `host` and
// `url`.
//
// A request that ends by a panic is counted when its response had started (a status was set, a byte written or a
// flush made): it is counted with the status and the bytes that were handed to net/http. A panic that handed nothing
// over is not counted. net/http drops an answer that it still holds in its buffer (nothing was flushed) when the
// handler panics, and the client then gets no response at all: the middleware cannot see that, so such a request is
// counted with the status that was set although no client received it. There is no honest label for it, and none is
// made up. The panic is not recovered here: it goes on to the recovery middleware or to the server. A panic after the
// connection was hijacked
// (a websocket upgrade) is not counted either: no status was sent to the client, and the middleware does not invent
// one; a hijacked connection that ends normally is counted with the status 200.
//
// The response size is the bytes of the body that were sent: none for a HEAD request (net/http drops what the handler
// writes to it), a 204 or a 304, and the bytes after compression when a compression middleware is inside this one.
//
// # Cost
//
// The series of a request are found without a lock and without building a label: the label values are resolved to the
// children of the vectors once for each combination of status, method, host and route, and kept in a copy-on-write
// snapshot (at most 1024 combinations; past that the vectors are used directly). A request allocates its writer
// wrapper and nothing else once its series are cached. Each new entry copies the snapshot (and the one of the route
// labels), so the first 1024 distinct routes, and as many combinations, allocate about 160 KB each (some 157 MB of
// garbage in all, once, which the garbage collector takes back): a client that can make new routes (a path with
// [WithUnmatchedPaths]) pays this once for the life of the process, never again.
//
// The package imports the Prometheus client; an application that does not import it does not link it.
package metrics

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/blackbirdworks/huma-middleware/internal/respwriter"
)

// Middleware is the net/http middleware signature.
type Middleware = func(http.Handler) http.Handler

// ErrNoRegisterer is returned by [Handler] for a nil [prometheus.Registerer]: the metrics are never registered with
// the default registry unless the caller passes it.
var ErrNoRegisterer = errors.New("metrics: no prometheus registerer")

// ErrHosts is returned by [Handler] for the hosts of [WithHosts] when the list is empty, or a host is empty, longer
// than 256 bytes, or not a name that a request can have (see [WithHosts]).
var ErrHosts = errors.New("metrics: invalid hosts")

// ErrHistogramOpts is returned by [Handler] when the histogram options that [WithHistogramOpts] makes are refused by
// the Prometheus client (buckets that do not increase, for one).
var ErrHistogramOpts = errors.New("metrics: invalid histogram options")

// collector is the middleware: its vectors and the guards of the labels that the client chooses.
type collector struct {
	vecs   vectors
	hosts  *labelGuard
	paths  *labelGuard
	routes *routeLabels
	series *seriesCache
	clock  func() time.Time
}

// request is the state of one request: the response writer wrapper. It is allocated for each request and never
// reused, because the handler can keep the writer it was given.
type request struct {
	w respwriter.Slot
}

// Handler returns the metrics middleware for a plain [http.Handler] and registers its collectors with reg. It fails
// for a nil registerer and when a collector is already registered (the metrics are registered once: share the
// returned middleware between the servers of a process), or an option is invalid ([ErrHosts]). The label values that
// the client chooses are bounded, with the defaults that are safe on the internet; see the package documentation.
func Handler(reg prometheus.Registerer, opts ...Option) (Middleware, error) {
	cfg, err := newConfig(opts)
	if err != nil {
		return nil, err
	}

	if reg == nil {
		return nil, ErrNoRegisterer
	}

	vecs, err := newVectors(cfg)
	if err != nil {
		return nil, err
	}

	if err = register(reg, vecs.collectors()); err != nil {
		return nil, err
	}

	vecs.series = newSeriesCache()
	// the host (and with WithUnmatchedPaths the path of a request that no route serves) comes from the client: the
	// number of values of these labels is bounded, the others are counted as "other".
	hosts := newLabelGuard(maxClientLabelValues, true)
	if cfg.hosts != nil {
		hosts = newFixedGuard(cfg.hosts)
	}

	var paths *labelGuard
	if cfg.paths {
		paths = newLabelGuard(maxClientLabelValues, false)
	}

	c := &collector{
		vecs:   vecs,
		hosts:  hosts,
		paths:  paths,
		routes: newRouteLabels(),
		series: vecs.series,
		clock:  cfg.clock,
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { c.serve(w, r, next) })
	}, nil
}

// register registers the collectors, and when one fails takes back the ones this call registered: a failed Handler
// leaves nothing in the registry, so it can be called again once the conflict is gone.
func register(reg prometheus.Registerer, collectors []prometheus.Collector) error {
	for i, c := range collectors {
		if err := reg.Register(c); err != nil {
			for _, done := range collectors[:i] {
				reg.Unregister(done)
			}

			return fmt.Errorf("register prometheus collector: %w", err)
		}
	}

	return nil
}

func (c *collector) serve(w http.ResponseWriter, r *http.Request, next http.Handler) {
	reqSize := approximateRequestSize(r)
	req := &request{}
	start := c.clock()

	// A request whose handler panicked is counted too when its response had started: the recovery aborts the connection
	// (http.ErrAbortHandler) after it logged the panic, and the client saw a response (cut short), so the series shows
	// it with the status that was sent. A panic that sent nothing is not counted. The deferred call does not recover:
	// the panic goes on.
	ended := false

	defer func() {
		if ended || req.w.Status() != 0 {
			c.observe(&req.w, r, reqSize, start)
		}
	}()

	next.ServeHTTP(req.w.Wrap(w), r)

	ended = true
}

// observe counts a request that ended: the code, the route and the sizes are the ones of the response as it was sent.
func (c *collector) observe(w *respwriter.Slot, r *http.Request, reqSize float64, start time.Time) {
	// a clock that went backwards (an injected one: the default reads a monotonic clock) gives zero, not a negative
	// duration that would shrink the sum of the histogram
	elapsed := max(0, c.clock().Sub(start)).Seconds()

	status := w.Status()
	if status == 0 {
		status = http.StatusOK
	}

	// only a request that was served (below 400) takes a new slot: a flood of refused requests (a wrong key, a path
	// that no route serves) can not fill the slots and turn the label of a real host into "other".
	admit := status < http.StatusBadRequest

	key := metricKey{
		code:   statusValue(status),
		method: methodValue(r.Method),
		host:   c.hosts.value(r.Host, admit),
		url:    routeValue(r, c.routes, c.paths, admit),
	}

	// net/http takes the bytes that a handler writes to a HEAD request and sends none of them: the response size is what
	// the client can read, so a HEAD answer has none
	size := float64(w.Size())
	if r.Method == http.MethodHead {
		size = 0
	}

	if entry, ok := c.series.get(key); ok {
		entry.duration.Observe(elapsed)
		entry.count.Inc()
		entry.reqSize.Observe(reqSize)
		entry.respSize.Observe(size)

		return
	}

	c.vecs.observeAndCache(key, elapsed, reqSize, size)
}

// approximateRequestSize is the size of the request as the metric counts it: the path, the method, the protocol, the
// headers, the host and the declared length of the body.
func approximateRequestSize(r *http.Request) float64 {
	size := 0
	if r.URL != nil {
		size = len(r.URL.Path)
	}

	size += len(r.Method) + len(r.Proto)

	for name, values := range r.Header {
		size += len(name)
		for _, value := range values {
			size += len(value)
		}
	}

	size += len(r.Host)

	// the declared length is the client's: it is added as a float, never as an integer that can wrap around
	total := float64(size)
	if r.ContentLength > 0 {
		total += float64(r.ContentLength)
	}

	return total
}
