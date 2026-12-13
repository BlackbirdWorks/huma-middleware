package metrics_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/metrics"
)

// matchedPattern says whether a mux pattern names a route: the mux gives a request the pattern "/" (or none) when no
// route served it.
func matchedPattern(pattern string) bool {
	route := pattern
	if _, after, found := strings.Cut(pattern, " "); found {
		route = after
	}

	return route != "" && route != "/"
}

// FuzzRoutePattern checks the label of the route for any mux pattern and any request path: it never panics, it is the
// same for the same pattern whatever the path (a value of a path parameter never reaches the label of a matched route,
// which is what keeps the number of series bounded), and the label of a matched route has no parameter braces left.
func FuzzRoutePattern(f *testing.F) {
	for _, seed := range [][2]string{
		{"GET /v1/feature/{flagKey}/eval", "/v1/feature/secret-1/eval"},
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
		require.NotContains(t, got, "{...}")
		require.NotContains(t, got, "{$}")
	})
}

// FuzzHandler checks that a request of any method, host, path and pattern is counted at most once and with no more than
// one series: the labels the client chooses never make a second series for the same request.
func FuzzHandler(f *testing.F) {
	f.Add("GET", "example.com", "/x", "GET /x", uint16(200))
	f.Add("BREW", "h\xff", "/\xff", "/", uint16(404))
	f.Add("POST", "", "", "", uint16(0))

	f.Fuzz(func(t *testing.T, method, host, path, pattern string, status uint16) {
		reg := prometheus.NewRegistry()
		mw, err := metrics.Handler(reg)
		require.NoError(t, err)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
		req.Method, req.Host, req.URL.Path = method, host, path

		code := int(status)%400 + 200

		serve(mw(routed(pattern, code, "")), req)

		total := 0
		for _, n := range counts(t, reg, reqTotal) {
			total += n
		}

		if utf8Valid(host) {
			require.Equal(t, 1, total, "counted once")
		} else {
			require.LessOrEqual(t, total, 1)
		}
	})
}

func utf8Valid(s string) bool { return strings.ToValidUTF8(s, "") == s }
