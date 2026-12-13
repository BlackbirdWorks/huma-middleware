package metrics

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Option configures [Handler].
type Option func(*config)

type config struct {
	histogram func(prometheus.HistogramOpts) prometheus.HistogramOpts
	clock     func() time.Time
	namespace string
	subsystem string
}

func newConfig(opts []Option) *config {
	cfg := &config{
		histogram: func(o prometheus.HistogramOpts) prometheus.HistogramOpts { return o },
		clock:     time.Now,
	}

	for _, opt := range opts {
		opt(cfg)
	}

	return cfg
}

// WithNamespace sets the namespace of the names of the metrics (default none).
func WithNamespace(namespace string) Option { return func(c *config) { c.namespace = namespace } }

// WithSubsystem sets the subsystem of the names of the metrics, after the namespace (default none).
func WithSubsystem(subsystem string) Option { return func(c *config) { c.subsystem = subsystem } }

// WithHistogramOpts changes the options of every histogram before it is created: the buckets, the native histogram
// settings. A nil function is ignored.
func WithHistogramOpts(fn func(prometheus.HistogramOpts) prometheus.HistogramOpts) Option {
	return func(c *config) {
		if fn != nil {
			c.histogram = fn
		}
	}
}

// WithClock sets the time source used for the duration of a request (default [time.Now]). A nil function is ignored.
func WithClock(now func() time.Time) Option {
	return func(c *config) {
		if now != nil {
			c.clock = now
		}
	}
}
