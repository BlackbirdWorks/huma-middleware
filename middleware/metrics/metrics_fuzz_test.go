package metrics_test

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/metrics"
	"github.com/blackbirdworks/huma-middleware/testhelpers/promtest"
)

// matchedPattern says whether a mux pattern names a route: the mux gives a request the pattern "/" (or none) when no
// route served it.
func matchedPattern(pattern string) bool {
	route := pattern
	if i := strings.IndexAny(pattern, " \t"); i >= 0 {
		route = strings.TrimLeft(pattern[i+1:], " \t")
	}

	return route != "" && route != "/"
}

// FuzzRoutePattern checks the label of the route for any mux pattern and any request path: it never panics, it is the
// same for the same pattern whatever the path (a value of a path parameter never reaches the label of a matched route,
// which is what keeps the number of series bounded).
func FuzzRoutePattern(f *testing.F) {
	for _, seed := range [][2]string{
		{"GET /v1/records/{itemKey}/eval", "/v1/records/secret-1/eval"},
		{"/", "/a/b"},
		{"", "/a"},
		{"GET /files/{path...}", "/files/x/y"},
		{"GET /d/{$}", "/d/"},
		{"/a/{x}/b/{y}", "/a/1/b/2"},
		{"GET /x/{id", "/x/1"},
		{"{", "/"},
		{"}{", "/"},
		{"GET  /x", "/x"},
		{"example.com/x/{id}", "/x/777"},
	} {
		f.Add(seed[0], seed[1])
	}

	f.Fuzz(func(t *testing.T, pattern, path string) {
		label := func(p string) string {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
			req.URL.Path = p
			req.Pattern = pattern

			return metrics.RoutePattern(req)
		}

		got := label(path)
		require.Equal(t, got, label(path), "the label is stable")

		if !matchedPattern(pattern) {
			require.Equal(t, path, got, "an unrouted request is labelled by its path")

			return
		}

		require.Equal(t, got, label("/another/"+path+"/value"), "the path of a routed request does not reach the label")
	})
}

// FuzzHandler checks that requests of any method, host, path and pattern are each counted once and with one series,
// and that with the default options the url label has at most the registered patterns and the unmatched label as
// values: the labels the client chooses never make a second series for the same request, and its path never reaches
// the url of a request that no route served.
func FuzzHandler(f *testing.F) {
	f.Add("GET", "example.com", "/x", "GET /x", uint16(200))
	f.Add("BREW", "h\xff", "/\xff", "/", uint16(404))
	f.Add("POST", "", "", "", uint16(0))
	f.Add("GET", "Example.COM.", "/a/b", "/", uint16(1))

	f.Fuzz(func(t *testing.T, method, host, path, pattern string, status uint16) {
		reg := prometheus.NewRegistry()
		mw, err := metrics.Handler(reg, metrics.WithClock(stepClock()))
		require.NoError(t, err)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
		req.Method, req.Host, req.URL.Path = method, host, path

		code := int(status)%400 + 200

		// the request that the fuzzed pattern serves, and one that no route serves
		serve(mw(routed(pattern, code, "")), req)
		serve(mw(routed("/", code, "")), req)

		// the gather of the whole registry holds for any label value the client chose
		got := promtest.CountsByLabel(t, reg, reqTotal, "code")
		require.Equal(t, map[string]int{strconv.Itoa(code): 2}, got, "counted once each")

		urls := promtest.CountsByLabel(t, reg, reqTotal, "url")
		require.LessOrEqual(t, len(urls), 2, "at most the one registered pattern and the unmatched label")
		require.Contains(t, urls, metrics.UnmatchedLabel)

		if !matchedPattern(pattern) {
			require.Equal(t, map[string]int{metrics.UnmatchedLabel: 2}, urls, "the path never reaches the url")
		}
	})
}

// maxLabelLen is the longest host that can have a label of its own.
const maxLabelLen = 256

// refFold is the label a host spelling has by the rule of WithHosts and of the host label, written again as a
// reference: ASCII lower case, one trailing dot of the name dropped, the port kept, an IPv6 literal lower-cased inside
// its brackets.
func refFold(host string) string {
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
	if !strings.HasPrefix(host, "[") {
		name = strings.TrimSuffix(name, ".")
	}

	folded := []byte(name)

	for i, c := range folded {
		if c >= 'A' && c <= 'Z' {
			folded[i] = c + 'a' - 'A'
		}
	}

	return string(folded) + host[end:]
}

// FuzzWithHosts checks that a request host gets the label of a named host exactly when the two fold to the same
// name, and is "other" for every other spelling: a trailing dot, a case, a port, brackets, a percent escape, white
// space, NUL, bytes that are not UTF-8 or a look-alike are each a different host and no way to a name.
func FuzzWithHosts(f *testing.F) {
	for _, seed := range [][2]string{
		{"example.com", "example.com"}, {"Example.COM", "example.com."}, {"example.com..", "example.com."},
		{"example.com", "example.com.."}, {"a.example:80", "A.EXAMPLE.:80"}, {"[::1]", "[::1]"}, {"[::1]", "[::1]."},
		{"a b", "a b"}, {"a\x00b", "a\x00b"}, {"ab", "a\xffb"}, {"a�b", "a\xffb"}, {"ex%61mple.com", "example.com"},
		{"xn--e1afmkfd.example", "пример.example"}, {"a..b", "a..b"}, {".", "."}, {"example.com", "example.com:"},
	} {
		f.Add(seed[0], seed[1])
	}

	f.Fuzz(func(t *testing.T, option, host string) {
		reg := prometheus.NewRegistry()

		mw, err := metrics.Handler(reg, metrics.WithClock(stepClock()), metrics.WithHosts(option))
		if err != nil {
			require.ErrorIs(t, err, metrics.ErrHosts)

			return
		}

		label := func(h string) string {
			before := promtest.CountsByLabel(t, reg, reqTotal, "host")

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/x", http.NoBody)
			req.Host = h
			serve(mw(routed("GET /x", http.StatusOK, "")), req)

			after := promtest.CountsByLabel(t, reg, reqTotal, "host")
			for value, n := range after {
				if n != before[value] {
					return value
				}
			}

			return ""
		}

		named := refFold(option)
		require.Equal(t, named, label(option), "the named host has its own label")

		want := other
		if len(host) <= maxLabelLen && utf8.ValidString(host) && refFold(host) == named {
			want = named
		}

		require.Equal(t, want, label(host))
	})
}
