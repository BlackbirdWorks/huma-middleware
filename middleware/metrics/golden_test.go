package metrics_test

import (
	"io"
	"net/http"
	"strings"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/blackbirdworks/huma-middleware/middleware/metrics"
)

// goldenRows is the output of two configurations, both the subsystem "service" with native histograms: the defaults,
// and the one of a consumer that labels the requests no route served by their path ([metrics.WithUnmatchedPaths]). For
// the fixed requests of [goldenRequests] it must produce the names, help, types, label sets, counts, bucket bounds and
// size sums of the fixture file, which was made by a metrics middleware that this package replaces, run unchanged on
// the same scenario. Only what does not depend on the clock is in it: the sums of the durations are left out.
func goldenRows() []row {
	native := metrics.WithHistogramOpts(func(opts prometheus.HistogramOpts) prometheus.HistogramOpts {
		opts.NativeHistogramBucketFactor = 1.1
		opts.NativeHistogramMaxBucketNumber = 160

		return opts
	})

	return []row{
		{
			name:     "prefixed native histograms output",
			ownClock: true,
			opts:     []metrics.Option{metrics.WithSubsystem("service"), native},
			requests: goldenRequests(),
			fixture:  "metrics/prefixed_native_histograms.txt",
			want:     outcome{built: true, exposition: "set from the fixture"},
		},
		{
			// the compatibility configuration: the requests that no route served are labelled by their path, as the
			// middleware that this package replaces does
			name:     "prefixed native histograms output, unmatched paths",
			ownClock: true,
			opts:     []metrics.Option{metrics.WithSubsystem("service"), native, metrics.WithUnmatchedPaths()},
			requests: goldenRequests(),
			fixture:  "metrics/prefixed_native_histograms_unmatched_paths.txt",
			want:     outcome{built: true, exposition: "set from the fixture"},
		},
	}
}

const goldenHost = "example.com"

// goldenRequests are the fixed list of requests of the scenario, served by [goldenMux].
func goldenRequests() []request {
	mux := goldenMux()
	list := []request{
		{method: http.MethodGet, host: goldenHost, path: item1},
		{method: http.MethodGet, host: goldenHost, path: "/items/2"},
		{method: http.MethodGet, host: "other.example", path: "/items/3"},
		{method: http.MethodPost, host: goldenHost, path: "/v1/records/abc/eval", body: strings.Repeat("b", 100)},
		{method: http.MethodPost, host: goldenHost, path: "/v1/records/def/eval", body: strings.Repeat("b", 7)},
		{host: goldenHost, path: "/files/a/b/c"},
		{host: goldenHost, path: "/dir/"},
		{host: goldenHost, path: "/fresh"},
		{host: goldenHost, path: "/teapot"},
		{host: goldenHost, path: "/bad"},
		{host: goldenHost, path: "/unauthorized"},
		{host: goldenHost, path: "/forbidden"},
		{host: goldenHost, path: "/big"},
		{host: goldenHost, path: "/boom"},
		{host: goldenHost, path: "/served/one"},
		{host: goldenHost, path: "/served/two"},
		{host: goldenHost, path: "/missing"},
		{host: "host-x.example", path: "/missing/else"},
		{method: brewMethod, host: goldenHost, path: "/items/4"},
		{method: http.MethodHead, host: goldenHost, path: "/items/5"},
	}

	for i := range list {
		list[i].handler = mux
	}

	return list
}

// goldenMux is the mux of the scenario: routes with parameters, every status that has a label, and a catch-all.
func goldenMux() *http.ServeMux {
	mux := http.NewServeMux()
	body := strings.Repeat("x", 3000)
	status := func(code int, text string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(code)
			_, _ = io.WriteString(w, text)
		}
	}

	mux.HandleFunc("GET /items/{id}", status(http.StatusOK, "item"))
	mux.HandleFunc("POST /v1/records/{itemKey}/eval", status(http.StatusOK, body))
	mux.HandleFunc("GET /files/{path...}", status(http.StatusOK, body+body))
	mux.HandleFunc("GET /dir/{$}", status(http.StatusNoContent, ""))
	mux.HandleFunc("GET /fresh", status(http.StatusNotModified, ""))
	mux.HandleFunc("GET /teapot", status(http.StatusTeapot, "tea"))
	mux.HandleFunc("GET /bad", status(http.StatusBadRequest, "bad"))
	mux.HandleFunc("GET /unauthorized", status(http.StatusUnauthorized, "no"))
	mux.HandleFunc("GET /forbidden", status(http.StatusForbidden, "no"))
	mux.HandleFunc("GET /big", status(http.StatusRequestEntityTooLarge, "no"))
	mux.HandleFunc("GET /boom", status(http.StatusInternalServerError, "boom"))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/served") {
			_, _ = io.WriteString(w, "served")

			return
		}

		w.WriteHeader(http.StatusNotFound)
	})

	return mux
}
