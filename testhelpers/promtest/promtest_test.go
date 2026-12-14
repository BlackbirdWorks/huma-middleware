package promtest_test

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"

	"github.com/blackbirdworks/huma-middleware/testhelpers/promtest"
)

// registry has a counter with two label sets and a histogram with one observation of 3.
func registry(t *testing.T) *prometheus.Registry {
	t.Helper()

	reg := prometheus.NewRegistry()
	counter := prometheus.NewCounterVec(
		prometheus.CounterOpts{Name: "hits_total", Help: "Hits."},
		[]string{"code", "path"},
	)
	hist := prometheus.NewHistogram(
		prometheus.HistogramOpts{Name: "size_bytes", Help: "Size.", Buckets: []float64{1, 10}},
	)
	reg.MustRegister(counter, hist)

	counter.WithLabelValues("200", "/a").Add(2)
	counter.WithLabelValues("200", "/b").Inc()
	counter.WithLabelValues("500", "/a").Inc()

	hist.Observe(3)

	return reg
}

// collidingRegistry has three series whose joined label text would be the same if the values were not quoted.
func collidingRegistry(t *testing.T) *prometheus.Registry {
	t.Helper()

	reg := prometheus.NewRegistry()
	pairs := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "pairs_total", Help: "Pairs."}, []string{"a", "b"})
	reg.MustRegister(pairs)
	pairs.WithLabelValues("x,b=y", "z").Inc()
	pairs.WithLabelValues("x", "y,b=z").Inc()
	pairs.WithLabelValues(`x",b="y`, "z").Inc()

	return reg
}

func TestCounts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		reg    func(t *testing.T) *prometheus.Registry
		want   map[string]int
		name   string
		family string
	}{
		{
			name:   "one entry per label set",
			reg:    registry,
			family: "hits_total",
			want: map[string]int{
				`code="200",path="/a"`: 2,
				`code="200",path="/b"`: 1,
				`code="500",path="/a"`: 1,
			},
		},
		{
			name:   "label sets that differ only by a separator inside a value stay apart",
			reg:    collidingRegistry,
			family: "pairs_total",
			want:   map[string]int{`a="x,b=y",b="z"`: 1, `a="x",b="y,b=z"`: 1, `a="x\",b=\"y",b="z"`: 1},
		},
		{name: "a family that does not exist", reg: registry, family: "nope", want: map[string]int{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, promtest.Counts(t, tt.reg(t), tt.family))
		})
	}
}

func TestCountsByLabel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		want  map[string]int
		name  string
		label string
	}{
		{name: "summed by code", label: "code", want: map[string]int{"200": 3, "500": 1}},
		{name: "summed by path", label: "path", want: map[string]int{"/a": 3, "/b": 1}},
		{name: "a label that does not exist", label: "nope", want: map[string]int{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, promtest.CountsByLabel(t, registry(t), "hits_total", tt.label))
		})
	}
}

func TestHistogram(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		wantSum   float64
		wantCount uint64
	}{
		{name: "sum and count of the only series", wantSum: 3, wantCount: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			sum, count := promtest.Histogram(t, registry(t), "size_bytes")

			assert.InDelta(t, tt.wantSum, sum, 0)
			assert.Equal(t, tt.wantCount, count)
		})
	}
}

func TestExposition(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		want string
	}{
		{
			name: "families and series sorted, histogram with count, sum and bounds",
			want: "# hits_total COUNTER Hits.\n" +
				"# size_bytes HISTOGRAM Size.\n" +
				"hits_total{code=\"200\",path=\"/a\"} value=2\n" +
				"hits_total{code=\"200\",path=\"/b\"} value=1\n" +
				"hits_total{code=\"500\",path=\"/a\"} value=1\n" +
				"size_bytes{} count=1 sum=3 buckets=1,10\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, promtest.Exposition(t, registry(t)))
		})
	}
}
