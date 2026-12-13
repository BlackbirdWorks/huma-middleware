package metrics_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/metrics"
	"github.com/blackbirdworks/huma-middleware/testhelpers/promtest"
)

// serveOne serves one routed request through the middleware that the options make, and returns the registry.
func serveOne(t *testing.T, opts ...metrics.Option) *prometheus.Registry {
	t.Helper()

	reg := prometheus.NewRegistry()
	mw, err := metrics.Handler(reg, opts...)
	require.NoError(t, err)

	serve(
		mw(routed("GET /x", http.StatusOK, "ok")),
		httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/x", http.NoBody),
	)

	return reg
}

func TestWithNamespace(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		want string
		opts []metrics.Option
	}{
		{name: "default", want: "requests_total"},
		{name: "namespace", opts: []metrics.Option{metrics.WithNamespace("app")}, want: "app_requests_total"},
		{
			name: "namespace and subsystem",
			opts: []metrics.Option{
				metrics.WithNamespace("app"),
				metrics.WithSubsystem("http"),
			},
			want: "app_http_requests_total",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Len(t, promtest.Counts(t, serveOne(t, tt.opts...), tt.want), 1)
		})
	}
}

func TestWithSubsystem(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		sub  string
		want string
	}{
		{name: "none", sub: "", want: "requests_total"},
		{name: "subsystem", sub: "sub", want: subReq},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Len(t, promtest.Counts(t, serveOne(t, metrics.WithSubsystem(tt.sub)), tt.want), 1)
		})
	}
}

func TestWithHistogramOpts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		fn          func(prometheus.HistogramOpts) prometheus.HistogramOpts
		name        string
		wantBuckets int
	}{
		{name: "nil keeps the defaults", fn: nil, wantBuckets: len(prometheus.DefBuckets)},
		{
			name: "own buckets", wantBuckets: 2,
			fn: func(o prometheus.HistogramOpts) prometheus.HistogramOpts {
				o.Buckets = []float64{1, 2}

				return o
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			families, err := serveOne(t, metrics.WithHistogramOpts(tt.fn)).Gather()
			require.NoError(t, err)

			got := -1

			for _, f := range families {
				if f.GetName() == "request_duration_seconds" {
					got = len(f.GetMetric()[0].GetHistogram().GetBucket())
				}
			}

			assert.Equal(t, tt.wantBuckets, got)
		})
	}
}

func TestWithClock(t *testing.T) {
	t.Parallel()

	tests := []struct {
		clock    func() time.Time
		name     string
		wantZero bool
	}{
		{name: "nil keeps the wall clock", clock: nil},
		{name: "stepping clock", clock: stepClock()},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			sum, count := promtest.Histogram(t, serveOne(t, metrics.WithClock(tt.clock)), "request_duration_seconds")

			assert.Equal(t, uint64(1), count)

			if tt.clock != nil {
				assert.InDelta(t, 1.0, sum, 0)
			} else {
				assert.GreaterOrEqual(t, sum, 0.0)
			}
		})
	}
}
