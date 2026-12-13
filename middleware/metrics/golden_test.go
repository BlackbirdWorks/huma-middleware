package metrics_test

import (
	"context"
	_ "embed"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/metrics"
)

// semaphoreGolden is the exposition of the fixed requests of [goldenScenario] as the middleware of the relay server
// (semaphore, pull request 533) produced it. It was made by running that code, unchanged, on the same scenario: the
// file prometheus.go of the relay with the type of its middleware stubbed, and this function copied as it is, in a
// scratch module outside both repositories, printing what it returned. Only what does not depend on the clock is in
// it: the sums of the durations are left out.
//
//go:embed testdata/semaphore_golden.txt
var semaphoreGolden string

// runGolden checks that the options of the relay (the subsystem "semaphore", native histograms) make this package
// produce, for the same requests, the names, help, types, label sets, counts, bucket bounds and size sums of the
// relay's own middleware.
func runGolden(t *testing.T) {
	t.Helper()

	reg := prometheus.NewRegistry()
	mw, err := metrics.Handler(reg,
		metrics.WithSubsystem("semaphore"),
		metrics.WithHistogramOpts(func(opts prometheus.HistogramOpts) prometheus.HistogramOpts {
			opts.NativeHistogramBucketFactor = 1.1
			opts.NativeHistogramMaxBucketNumber = 160

			return opts
		}))
	require.NoError(t, err)

	assert.Equal(t, semaphoreGolden, goldenScenario(mw, reg))
}

const goldenHost = "example.com"

// goldenScenario serves the fixed list of requests through the middleware and dumps what the registry gathered: the
// names, the help, the type, the label sets, the counts, the bounds of the buckets and the sums of the sizes
// (the sums of the durations depend on the clock and are left out).
func goldenScenario(mw func(http.Handler) http.Handler, reg *prometheus.Registry) string {
	handler := mw(goldenMux())

	requests := []struct {
		method, host, target string
		body                 int
	}{
		{http.MethodGet, goldenHost, "/items/1", 0},
		{http.MethodGet, goldenHost, "/items/2", 0},
		{http.MethodGet, "other.example", "/items/3", 0},
		{http.MethodPost, goldenHost, "/v1/feature/abc/eval", 100},
		{http.MethodPost, goldenHost, "/v1/feature/def/eval", 7},
		{http.MethodGet, goldenHost, "/files/a/b/c", 0},
		{http.MethodGet, goldenHost, "/dir/", 0},
		{http.MethodGet, goldenHost, "/fresh", 0},
		{http.MethodGet, goldenHost, "/teapot", 0},
		{http.MethodGet, goldenHost, "/bad", 0},
		{http.MethodGet, goldenHost, "/unauthorized", 0},
		{http.MethodGet, goldenHost, "/forbidden", 0},
		{http.MethodGet, goldenHost, "/big", 0},
		{http.MethodGet, goldenHost, "/boom", 0},
		{http.MethodGet, goldenHost, "/served/one", 0},
		{http.MethodGet, goldenHost, "/served/two", 0},
		{http.MethodGet, goldenHost, "/missing", 0},
		{http.MethodGet, "host-x.example", "/missing/else", 0},
		{"BREW", goldenHost, "/items/4", 0},
		{http.MethodHead, goldenHost, "/items/5", 0},
	}

	for _, rq := range requests {
		var reqBody io.Reader = http.NoBody
		if rq.body > 0 {
			reqBody = strings.NewReader(strings.Repeat("b", rq.body))
		}

		req := httptest.NewRequestWithContext(context.Background(), rq.method, rq.target, reqBody)
		req.Host = rq.host
		handler.ServeHTTP(httptest.NewRecorder(), req)
	}

	return goldenDump(reg)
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
	mux.HandleFunc("POST /v1/feature/{flagKey}/eval", status(http.StatusOK, body))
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

// goldenDump writes what the registry gathered, sorted.
func goldenDump(reg *prometheus.Registry) string {
	families, err := reg.Gather()
	if err != nil {
		panic(err)
	}

	var lines []string

	for _, f := range families {
		lines = append(lines, "# "+f.GetName()+" "+f.GetType().String()+" "+f.GetHelp())

		for _, m := range f.GetMetric() {
			labels := make([]string, 0, len(m.GetLabel()))
			for _, l := range m.GetLabel() {
				labels = append(labels, l.GetName()+"="+strconv.Quote(l.GetValue()))
			}

			sort.Strings(labels)

			line := f.GetName() + "{" + strings.Join(labels, ",") + "}"

			switch {
			case m.GetCounter() != nil:
				line += " value=" + strconv.FormatFloat(m.GetCounter().GetValue(), 'f', -1, 64)
			case m.GetHistogram() != nil:
				h := m.GetHistogram()
				line += " count=" + strconv.FormatUint(h.GetSampleCount(), 10)

				if !strings.Contains(f.GetName(), "duration") {
					line += " sum=" + strconv.FormatFloat(h.GetSampleSum(), 'f', -1, 64)
				}

				bounds := make([]string, 0, len(h.GetBucket()))
				for _, b := range h.GetBucket() {
					bounds = append(bounds, strconv.FormatFloat(b.GetUpperBound(), 'g', -1, 64))
				}

				line += " buckets=" + strings.Join(bounds, ",")
			}

			lines = append(lines, line)
		}
	}

	sort.Strings(lines)

	return strings.Join(lines, "\n") + "\n"
}
