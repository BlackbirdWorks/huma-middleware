package metrics

import (
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"
)

// RoutePattern returns the route that served the request, in the form of the labels of the metrics: the path
// template with its parameters written ":name" ("/items/:id"), or the path of the request when no
// route matched (the mux answers it with the pattern "/").
func RoutePattern(r *http.Request) string {
	if namesPath(r.Pattern) {
		return r.URL.Path
	}

	return routeLabel(routeOf(r.Pattern))
}

// routeOf is the path part of a mux pattern, which may start with a method: the mux takes any run of spaces and tabs
// after it.
func routeOf(pattern string) string {
	if i := strings.IndexAny(pattern, " \t"); i >= 0 {
		return strings.TrimLeft(pattern[i+1:], " \t")
	}

	return pattern
}

// namesPath says that the pattern is no route of the mux: the request that has it is labelled by its path.
func namesPath(pattern string) bool {
	route := routeOf(pattern)

	return route == "" || route == "/"
}

// routeLabel writes the parameters of a mux pattern ":name", a rest-of-path parameter "*", and drops the "{$}" that
// anchors a path ending with a slash.
func routeLabel(pattern string) string {
	var b strings.Builder

	for {
		start := strings.IndexByte(pattern, '{')
		if start < 0 {
			break
		}

		end := strings.IndexByte(pattern[start:], '}')
		if end < 0 {
			break
		}

		_, _ = b.WriteString(pattern[:start])

		name := pattern[start+1 : start+end]
		switch {
		case name == "$":
		case strings.HasSuffix(name, "..."):
			_, _ = b.WriteString("*")
		default:
			_, _ = b.WriteString(":" + name)
		}

		pattern = pattern[start+end+1:]
	}

	_, _ = b.WriteString(pattern)

	return b.String()
}

// maxClientLabelValues is how many distinct values of a label that the client chooses (the host, the path that no
// route serves) get a series each.
const maxClientLabelValues = 64

// maxClientLabelLen is the longest value of a label that the client chooses that gets a series: a longer host or
// path is "other", so that the kept values (and the series made of them) hold a bounded amount of memory.
const maxClientLabelLen = 256

// maxMetricSeries is how many resolved HTTP metric label tuples are kept in the lock-free cache.
const maxMetricSeries = 1024

// otherLabel is the value of a label that is past its limit.
const otherLabel = "other"

type metricKey struct {
	code   string
	method string
	host   string
	url    string
}

type children struct {
	duration prometheus.Observer
	count    prometheus.Counter
	reqSize  prometheus.Observer
	respSize prometheus.Observer
}

// seriesCache maps a resolved label tuple to its pre-resolved Prometheus child metrics via copy-on-write snapshots so
// steady-state requests observe without taking a lock or hashing label strings.
type seriesCache struct {
	snap atomic.Pointer[map[metricKey]children]
	mu   sync.Mutex
}

func newSeriesCache() *seriesCache {
	c := &seriesCache{}
	m := map[metricKey]children{}
	c.snap.Store(&m)

	return c
}

func (c *seriesCache) get(key metricKey) (children, bool) {
	s, ok := (*c.snap.Load())[key]

	return s, ok
}

func (c *seriesCache) put(key metricKey, series children) {
	c.mu.Lock()
	defer c.mu.Unlock()

	cur := *c.snap.Load()
	if _, held := cur[key]; held || len(cur) >= maxMetricSeries {
		return
	}

	next := make(map[metricKey]children, len(cur)+1)
	maps.Copy(next, cur)

	cloned := metricKey{
		code:   strings.Clone(key.code),
		method: strings.Clone(key.method),
		host:   strings.Clone(key.host),
		url:    strings.Clone(key.url),
	}
	next[cloned] = series
	c.snap.Store(&next)
}

// UnmatchedLabel is the value of the url label of a request that no route served, unless [WithUnmatchedPaths] labels it
// by its path. It can not be the label of a route: the label of a route is a pattern of the mux, which holds a slash.
const UnmatchedLabel = "unmatched"

// routeValue is the url label of a request: its route, or when no route serves it [UnmatchedLabel] (or, with
// [WithUnmatchedPaths], its path through a guard: the path is the client's).
func routeValue(r *http.Request, routes *routeLabels, paths *labelGuard, admit bool) string {
	if route, ok := routes.cached(r.Pattern); ok {
		return route
	}

	if namesPath(r.Pattern) {
		if paths == nil {
			return UnmatchedLabel
		}

		return paths.value(r.URL.Path, admit)
	}

	return routes.store(r)
}

// statusValue is the code label of a status: the text of the number, without building it for the usual ones.
func statusValue(status int) string {
	switch status {
	case http.StatusOK:
		return "200"
	case http.StatusNoContent:
		return "204"
	case http.StatusNotModified:
		return "304"
	case http.StatusBadRequest:
		return "400"
	case http.StatusUnauthorized:
		return "401"
	case http.StatusForbidden:
		return "403"
	case http.StatusNotFound:
		return "404"
	case http.StatusRequestEntityTooLarge:
		return "413"
	case http.StatusInternalServerError:
		return "500"
	default:
		if status < minStatus || status > maxStatus {
			return otherLabel
		}

		return strconv.Itoa(status)
	}
}

// minStatus and maxStatus are the bounds of an HTTP status code (RFC 9110 section 15): a code outside them is not
// a status the server could have sent, and takes no label of its own.
const (
	minStatus = 100
	maxStatus = 999
)

// maxRouteLabels is the number of route labels that are kept. The mux sets the pattern of a request from the
// patterns it was given, so there are as many as there are routes; the limit guards against a mux that does
// otherwise: past it a new pattern is "other".
const maxRouteLabels = 1024

// routeLabels keeps the sanitized label of each pattern of the mux via copy-on-write snapshots so a steady-state
// request resolves its route label without locking or re-validating UTF-8.
type routeLabels struct {
	snap atomic.Pointer[map[string]string]
	mu   sync.Mutex
}

func newRouteLabels() *routeLabels {
	l := &routeLabels{}
	m := map[string]string{}
	l.snap.Store(&m)

	return l
}

func (l *routeLabels) cached(pattern string) (string, bool) {
	label, ok := (*l.snap.Load())[pattern]

	return label, ok
}

// store sanitizes [RoutePattern] once for a routed request and caches it under r.Pattern when below maxRouteLabels.
func (l *routeLabels) store(r *http.Request) string {
	label := strings.ToValidUTF8(RoutePattern(r), "\uFFFD")

	l.mu.Lock()
	defer l.mu.Unlock()

	cur := *l.snap.Load()
	// a pattern that another request stored between the lookup that missed and this lock keeps its label, whether or not
	// the set has since filled up: only a pattern that is not in the set is refused at the cap (the second of two
	// requests for the same new pattern is not "other"). Storing it again is the same entry.
	if _, held := cur[r.Pattern]; !held && len(cur) >= maxRouteLabels {
		// a pattern that the mux was not registered with (the mux redirect of a CONNECT request names a path of the
		// client) can not make a series past the bound
		return otherLabel
	}

	next := make(map[string]string, len(cur)+1)
	maps.Copy(next, cur)
	next[strings.Clone(r.Pattern)] = label
	l.snap.Store(&next)

	return label
}

// methodValue is the method label of a request: the method when it is a standard one, "other" for a token that the
// client made up (any token is a valid method for net/http: a series for each would grow without bound).
func methodValue(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete,
		http.MethodConnect, http.MethodOptions, http.MethodTrace:
		return method
	default:
		return otherLabel
	}
}

// maxAliases is how many spellings of a label value (a raw host that is folded or repaired) are remembered, so that a
// value that needs folding is resolved from the cache after its first sight, without an allocation.
const maxAliases = 4 * maxClientLabelValues

// guardState is one snapshot of a [labelGuard]: the labels that hold a slot, and the raw values already resolved.
type guardState struct {
	labels  map[string]struct{}
	resolve map[string]string
}

// labelGuard limits the values of a label that the client chooses: the first limit values (of at most
// maxClientLabelLen bytes, repaired to UTF-8, and folded when fold is set) that come with a served request are kept,
// every other value is "other". With a fixed list nothing the client sends takes a slot: only the values of the list
// are kept. Its memory is bounded by the limit, and steady-state reads are lock-free via a copy-on-write snapshot.
type labelGuard struct {
	snap  atomic.Pointer[guardState]
	limit int
	mu    sync.Mutex
	fold  bool
	fixed bool
}

// newLabelGuard is a guard of the first limit values; fold normalises a host before it takes a slot.
func newLabelGuard(limit int, fold bool) *labelGuard {
	g := &labelGuard{limit: limit, fold: fold}
	g.snap.Store(&guardState{labels: map[string]struct{}{}, resolve: map[string]string{}})

	return g
}

// newFixedGuard is a guard that keeps exactly the values of the list (already normalised and accepted by
// [validHost]: each is its own normal form, so seeding it as a spelling of itself is true), and no other.
func newFixedGuard(values []string) *labelGuard {
	g := &labelGuard{fold: true, fixed: true}
	st := &guardState{labels: make(map[string]struct{}, len(values)), resolve: map[string]string{}}

	for _, v := range values {
		st.labels[v] = struct{}{}
		st.resolve[v] = v
	}

	g.snap.Store(st)

	return g
}

// normalize is the label a raw value would take: folded when the guard folds, repaired to UTF-8.
func (g *labelGuard) normalize(raw string) string {
	if g.fold {
		raw = foldHost(raw)
	}

	// a value that is not UTF-8 is repaired before it is kept, as Prometheus refuses such a label value
	return strings.ToValidUTF8(raw, "\uFFFD")
}

func (g *labelGuard) value(raw string, admit bool) string {
	if label, ok := g.snap.Load().resolve[raw]; ok {
		return label
	}

	if len(raw) > maxClientLabelLen {
		return otherLabel
	}

	label := g.normalize(raw)
	st := g.snap.Load()

	if _, ok := st.labels[label]; ok {
		// with the spellings full there is nothing to remember: no lock for a spelling that can not be kept
		if len(st.resolve) < maxAliases {
			g.remember(raw, label)
		}

		return label
	}

	// the slots are full (or the list is fixed, or the request was refused): a new value is "other" without the lock, so
	// a flood of random values costs no contention once the slots are taken
	if !admit || g.fixed || len(st.labels) >= g.limit {
		return otherLabel
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	cur := g.snap.Load()
	if _, held := cur.labels[label]; !held && len(cur.labels) >= g.limit {
		return otherLabel
	}

	g.publish(cur, raw, label)

	return label
}

// remember keeps raw as a spelling of a label that holds a slot.
func (g *labelGuard) remember(raw, label string) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.publish(g.snap.Load(), raw, label)
}

// publish stores a new snapshot with the label (a slot) and the spelling raw of it, when there is room for them. The
// caller holds the lock.
func (g *labelGuard) publish(cur *guardState, raw, label string) {
	_, held := cur.labels[label]

	_, known := cur.resolve[raw]
	if held && (known || len(cur.resolve) >= maxAliases) {
		return
	}

	next := &guardState{labels: cur.labels, resolve: cur.resolve}

	if !held {
		next.labels = make(map[string]struct{}, len(cur.labels)+1)
		maps.Copy(next.labels, cur.labels)
		next.labels[strings.Clone(label)] = struct{}{}
	}

	if !known && len(cur.resolve) < maxAliases {
		next.resolve = make(map[string]string, len(cur.resolve)+1)
		maps.Copy(next.resolve, cur.resolve)
		next.resolve[strings.Clone(raw)] = label
	}

	g.snap.Store(next)
}

// validHost says whether a host that the consumer names ([WithHosts]) is a label that a request can have: it is its own
// normal form after one fold (no second trailing dot), valid UTF-8 without the replacement character (the repair of
// a byte that is not UTF-8 writes it, so a request could otherwise reach the label by sending such a byte), without
// a space or control character (NUL included), and a name without an empty label ("a..b", ".a", "..").
func validHost(host string) bool {
	if !utf8.ValidString(host) || foldHost(host) != host {
		return false
	}

	for _, r := range host {
		if r <= ' ' || r == 0x7f || r == utf8.RuneError {
			return false
		}
	}

	if strings.HasPrefix(host, "[") {
		return true // an IPv6 literal has no labels
	}

	return !slices.Contains(strings.Split(hostName(host), "."), "")
}

// hostName is the name part of a host: without the port.
func hostName(host string) string {
	if strings.Count(host, ":") == 1 {
		return host[:strings.IndexByte(host, ':')]
	}

	return host
}

// foldHost is the host as one series: lower case (ASCII), one trailing dot of the name dropped, the port as it is. An
// IPv6 literal is lower-cased inside its brackets. A host that is already in this form is returned as it is, with no
// allocation.
func foldHost(host string) string {
	end := len(host)

	switch {
	case strings.HasPrefix(host, "["):
		if i := strings.IndexByte(host, ']'); i >= 0 {
			end = i + 1
		}
	case strings.Count(host, ":") == 1:
		end = strings.IndexByte(host, ':')
	}

	name := host[:end]
	dot := !strings.HasPrefix(host, "[") && strings.HasSuffix(name, ".")

	if !dot && !hasUpper(name) {
		return host
	}

	if dot {
		name = name[:len(name)-1]
	}

	b := make([]byte, 0, len(host))

	for i := range len(name) {
		c := name[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}

		b = append(b, c)
	}

	return string(append(b, host[end:]...))
}

// hasUpper says whether s holds an ASCII capital.
func hasUpper(s string) bool {
	for i := range len(s) {
		if s[i] >= 'A' && s[i] <= 'Z' {
			return true
		}
	}

	return false
}
