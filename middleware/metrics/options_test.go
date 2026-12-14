package metrics_test

import (
	"net/http"
	"net/http/httptest"
	"strconv"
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

	type result struct {
		buckets int
		empty   bool
	}

	tests := []struct {
		fn      func(prometheus.HistogramOpts) prometheus.HistogramOpts
		wantErr error
		name    string
		want    result
	}{
		{name: "nil keeps the defaults", fn: nil, want: result{buckets: len(prometheus.DefBuckets)}},
		{name: "own buckets", fn: buckets(1, 2), want: result{buckets: 2}},
		{
			name: "buckets that do not increase", fn: buckets(2, 1), wantErr: metrics.ErrHistogramOpts,
			want: result{empty: true},
		},
		{name: "equal buckets", fn: buckets(1, 1), wantErr: metrics.ErrHistogramOpts, want: result{empty: true}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			reg := prometheus.NewRegistry()
			mw, err := metrics.Handler(reg, metrics.WithHistogramOpts(tt.fn))
			require.ErrorIs(t, err, tt.wantErr)

			got := result{empty: promtest.Exposition(t, reg) == "\n"}
			if mw != nil {
				serve(
					mw(routed("GET /x", http.StatusOK, "ok")),
					httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/x", http.NoBody),
				)

				got.buckets = durationBuckets(t, reg)
				got.empty = false
			}

			assert.Equal(t, tt.want, got)
		})
	}
}

// durationBuckets is the number of buckets of the histogram of the durations.
func durationBuckets(t *testing.T, reg *prometheus.Registry) int {
	t.Helper()

	families, err := reg.Gather()
	require.NoError(t, err)

	for _, f := range families {
		if f.GetName() == durationFamily {
			return len(f.GetMetric()[0].GetHistogram().GetBucket())
		}
	}

	return -1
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

			sum, count := promtest.Histogram(t, serveOne(t, metrics.WithClock(tt.clock)), durationFamily)

			assert.Equal(t, uint64(1), count)
			assert.InDelta(t, tt.wantSum, sum, 0)
		})
	}
}

func TestWithHosts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		host    string
		wantErr string
		want    string
		hosts   []string
	}{
		{name: "a named host", hosts: []string{aExample}, host: aExample, want: aExample},
		{name: "a named host in capitals", hosts: []string{"A.Example."}, host: aExample, want: aExample},
		{
			name:  "a client spelling of a named host",
			hosts: []string{aExample},
			host:  "A.EXAMPLE.",
			want:  aExample,
		},
		{name: "another host", hosts: []string{aExample}, host: "b.example", want: other},
		{name: "no list", wantErr: "metrics: invalid hosts: empty list"},
		{name: "an empty host", hosts: []string{""}, wantErr: `metrics: invalid hosts: ""`},
		{
			name:    "two trailing dots are refused",
			hosts:   []string{twoDots},
			wantErr: "metrics: invalid hosts: " + strconv.Quote(twoDots),
		},
		{
			name:  "the one trailing dot of the port form",
			hosts: []string{"a.example.:80"},
			host:  "A.example.:80",
			want:  "a.example:80",
		},
		{name: "a dot only", hosts: []string{"."}, wantErr: `metrics: invalid hosts: "."`},
		{name: "an empty label", hosts: []string{"a..example"}, wantErr: `metrics: invalid hosts: "a..example"`},
		{name: "a leading dot", hosts: []string{".example"}, wantErr: `metrics: invalid hosts: ".example"`},
		{name: "an empty name with a port", hosts: []string{":80"}, wantErr: `metrics: invalid hosts: ":80"`},
		{name: "a space", hosts: []string{spaceHost}, wantErr: "metrics: invalid hosts: " + strconv.Quote(spaceHost)},
		{name: "a nul", hosts: []string{nulHost}, wantErr: "metrics: invalid hosts: " + strconv.Quote(nulHost)},
		{
			name:    "not utf-8",
			hosts:   []string{badUTF8Host},
			wantErr: "metrics: invalid hosts: " + strconv.Quote(badUTF8Host),
		},
		{
			name:    "the replacement character",
			hosts:   []string{"a\ufffdb"},
			wantErr: "metrics: invalid hosts: \"a\ufffdb\"",
		},
		{name: "an ipv6 literal", hosts: []string{v6Port}, host: v6Port, want: v6Port},
		{
			name:  "a request spelled with the surplus dot",
			hosts: []string{exampleHost},
			host:  twoDots,
			want:  other,
		},
		{name: "a request that is not utf-8", hosts: []string{"ab"}, host: badUTF8Host, want: other},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			reg := prometheus.NewRegistry()
			mw, err := metrics.Handler(reg, metrics.WithClock(stepClock()), metrics.WithHosts(tt.hosts...))

			if tt.wantErr != "" {
				require.ErrorIs(t, err, metrics.ErrHosts)
				assert.EqualError(t, err, tt.wantErr)

				return
			}

			require.NoError(t, err)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/x", http.NoBody)
			req.Host = tt.host
			serve(mw(routed("GET /x", http.StatusOK, "ok")), req)

			assert.Equal(t, map[string]int{tt.want: 1}, promtest.CountsByLabel(t, reg, reqTotal, "host"))
		})
	}
}

func TestWithUnmatchedPaths(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		want string
		opts []metrics.Option
	}{
		{name: "default", want: metrics.UnmatchedLabel},
		{name: "by path", opts: []metrics.Option{metrics.WithUnmatchedPaths()}, want: "/x"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			reg := prometheus.NewRegistry()
			mw, err := metrics.Handler(reg, append([]metrics.Option{metrics.WithClock(stepClock())}, tt.opts...)...)
			require.NoError(t, err)

			serve(
				mw(routed("/", http.StatusOK, "ok")),
				httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/x", http.NoBody),
			)

			assert.Equal(t, map[string]int{tt.want: 1}, promtest.CountsByLabel(t, reg, reqTotal, "url"))
		})
	}
}
