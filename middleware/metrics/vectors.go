package metrics

import (
	"fmt"

	"github.com/prometheus/client_golang/prometheus"
)

// sizeBuckets are the buckets of the size histograms: 1 KiB to 10 MiB.
func sizeBuckets() []float64 {
	const (
		kb = 1 << 10
		mb = 1 << 20
	)

	return []float64{1 * kb, 2 * kb, 5 * kb, 10 * kb, 100 * kb, 500 * kb, 1 * mb, 2.5 * mb, 5 * mb, 10 * mb}
}

// vectors are the four collectors of the metrics, and the cache of their children.
type vectors struct {
	count    *prometheus.CounterVec
	duration *prometheus.HistogramVec
	reqSize  *prometheus.HistogramVec
	respSize *prometheus.HistogramVec
	series   *seriesCache
}

// newVectors makes the four collectors. It fails for histogram options that the Prometheus client refuses (buckets
// that do not increase): the client checks them only when the first series is made, and a request must never be the
// one to panic.
func newVectors(cfg *config) (vectors, error) {
	labels := []string{"code", "method", "host", "url"}

	duration := cfg.histogram(prometheus.HistogramOpts{
		Namespace: cfg.namespace,
		Subsystem: cfg.subsystem,
		Name:      "request_duration_seconds",
		Help:      "The HTTP request latencies in seconds.",
		Buckets:   prometheus.DefBuckets,
	})
	respSize := cfg.histogram(prometheus.HistogramOpts{
		Namespace: cfg.namespace,
		Subsystem: cfg.subsystem,
		Name:      "response_size_bytes",
		Help:      "The HTTP response sizes in bytes.",
		Buckets:   sizeBuckets(),
	})
	reqSize := cfg.histogram(prometheus.HistogramOpts{
		Namespace: cfg.namespace,
		Subsystem: cfg.subsystem,
		Name:      "request_size_bytes",
		Help:      "The HTTP request sizes in bytes.",
		Buckets:   sizeBuckets(),
	})

	for _, opts := range []prometheus.HistogramOpts{duration, respSize, reqSize} {
		if err := checkHistogram(opts); err != nil {
			return vectors{}, err
		}
	}

	return vectors{
		count: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: cfg.namespace,
			Subsystem: cfg.subsystem,
			Name:      "requests_total",
			Help:      "How many HTTP requests processed, partitioned by status code and HTTP method.",
		}, labels),
		duration: prometheus.NewHistogramVec(duration, labels),
		respSize: prometheus.NewHistogramVec(respSize, labels),
		reqSize:  prometheus.NewHistogramVec(reqSize, labels),
	}, nil
}

// checkHistogram makes a histogram of the options and drops it: the Prometheus client reports options it refuses only
// by a panic, which is turned into an error here, once, when the middleware is made.
func checkHistogram(opts prometheus.HistogramOpts) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%w: %s: %v", ErrHistogramOpts, opts.Name, r)
		}
	}()

	_ = prometheus.NewHistogram(opts)

	return nil
}

// collectors lists the collectors in the order they are registered.
func (v vectors) collectors() []prometheus.Collector {
	return []prometheus.Collector{v.count, v.duration, v.respSize, v.reqSize}
}

// observeAndCache observes through the vectors, and keeps the children for the next request of the same key when all
// four were resolved.
func (v vectors) observeAndCache(key metricKey, elapsed, reqSize, respSize float64) {
	durObs, durErr := v.duration.GetMetricWithLabelValues(key.code, key.method, key.host, key.url)
	if durErr == nil {
		durObs.Observe(elapsed)
	}

	cntObs, cntErr := v.count.GetMetricWithLabelValues(key.code, key.method, key.host, key.url)
	if cntErr == nil {
		cntObs.Inc()
	}

	reqObs, reqErr := v.reqSize.GetMetricWithLabelValues(key.code, key.method, key.host, key.url)
	if reqErr == nil {
		reqObs.Observe(reqSize)
	}

	respObs, respErr := v.respSize.GetMetricWithLabelValues(key.code, key.method, key.host, key.url)
	if respErr == nil {
		respObs.Observe(respSize)
	}

	if durErr == nil && cntErr == nil && reqErr == nil && respErr == nil {
		v.series.put(key, children{duration: durObs, count: cntObs, reqSize: reqObs, respSize: respObs})
	}
}
