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
	// the baseline clock comes first: an option of the caller replaces it, and a nil clock keeps it
	mw, err := metrics.Handler(reg, append([]metrics.Option{metrics.WithClock(stepClock())}, opts...)...)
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

	buckets := func(b ...float64) func(prometheus.HistogramOpts) prometheus.HistogramOpts {
		return func(o prometheus.HistogramOpts) prometheus.HistogramOpts {
			o.Buckets = b

			return o
		}
	}

	tests := []struct {
		fn          func(prometheus.HistogramOpts) prometheus.HistogramOpts
		wantErr     error
		name        string
		wantBuckets int
	}{
		{name: "nil keeps the defaults", fn: nil, wantBuckets: len(prometheus.DefBuckets)},
		{name: "own buckets", fn: buckets(1, 2), wantBuckets: 2},
		{name: "buckets that do not increase", fn: buckets(2, 1), wantErr: metrics.ErrHistogramOpts},
		{name: "equal buckets", fn: buckets(1, 1), wantErr: metrics.ErrHistogramOpts},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			reg := prometheus.NewRegistry()
			mw, err := metrics.Handler(reg, metrics.WithHistogramOpts(tt.fn))
			require.ErrorIs(t, err, tt.wantErr)

			if tt.wantErr != nil {
				assert.Nil(t, mw)
				assert.Equal(t, "\n", promtest.Exposition(t, reg), "nothing is registered")

				return
			}

			serve(
				mw(routed("GET /x", http.StatusOK, "ok")),
				httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/x", http.NoBody),
			)

			got := -1

			families, err := reg.Gather()
			require.NoError(t, err)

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
		clock   func() time.Time
		name    string
		wantSum float64
	}{
		{name: "nil keeps the clock that was set", clock: nil, wantSum: 1},
		{name: "own clock", clock: stepClockBy(2 * time.Second), wantSum: 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			sum, count := promtest.Histogram(t, serveOne(t, metrics.WithClock(tt.clock)), "request_duration_seconds")

			assert.Equal(t, uint64(1), count)
			assert.InDelta(t, tt.wantSum, sum, 0)
		})
	}
}
