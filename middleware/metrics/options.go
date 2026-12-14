package metrics

import (
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Option configures [Handler].
type Option func(*config) error

type config struct {
	histogram func(prometheus.HistogramOpts) prometheus.HistogramOpts
	clock     func() time.Time
	namespace string
	subsystem string
	hosts     []string
	paths     bool
}

func newConfig(opts []Option) (*config, error) {
	cfg := &config{
		histogram: func(o prometheus.HistogramOpts) prometheus.HistogramOpts { return o },
		clock:     time.Now,
	}

	for _, opt := range opts {
		if err := opt(cfg); err != nil {
			return nil, err
		}
	}

	return cfg, nil
}

// WithNamespace sets the namespace of the names of the metrics (default none).
func WithNamespace(namespace string) Option {
	return func(c *config) error {
		c.namespace = namespace

		return nil
	}
}

// WithSubsystem sets the subsystem of the names of the metrics, after the namespace (default none).
func WithSubsystem(subsystem string) Option {
	return func(c *config) error {
		c.subsystem = subsystem

		return nil
	}
}

// WithHistogramOpts changes the options of every histogram before it is created: the buckets, the native histogram
// settings. A nil function is ignored.
func WithHistogramOpts(fn func(prometheus.HistogramOpts) prometheus.HistogramOpts) Option {
	return func(c *config) error {
		if fn != nil {
			c.histogram = fn
		}

		return nil
	}
}

// WithClock sets the time source used for the duration of a request (default [time.Now]). A nil function is ignored. A
// duration is never negative: a clock that goes backwards observes zero.
func WithClock(now func() time.Time) Option {
	return func(c *config) error {
		if now != nil {
			c.clock = now
		}

		return nil
	}
}

// WithHosts names the hosts that get a `host` label value of their own: only those (written as the label is: lower
// case, no trailing dot, the port kept; a spelling that differs in case or by one trailing dot is the same host), and
// every other host is "other". No host that the client chooses takes a slot, so a client can not fill the slots
// before the real hosts arrive. This is what a server on the internet should pass: without it the first 64 distinct
// hosts of served requests take a slot each, in the order they arrive. An empty list, an empty host or a host over 256
// bytes is [ErrHosts], and so is the name "other", the label of every host that is not listed. A name that has a
// trailing dot or capitals is folded before it is kept.
func WithHosts(hosts ...string) Option {
	return func(c *config) error {
		if len(hosts) == 0 {
			return fmt.Errorf("%w: empty list", ErrHosts)
		}

		list := make([]string, 0, len(hosts))

		for _, host := range hosts {
			if host == "" || len(host) > maxClientLabelLen {
				return fmt.Errorf("%w: %q", ErrHosts, host)
			}

			label := foldHost(host)
			if label == otherLabel || !validHost(label) {
				return fmt.Errorf("%w: %q", ErrHosts, host)
			}

			list = append(list, label)
		}

		c.hosts = list

		return nil
	}
}

// WithUnmatchedPaths labels a request that no route served by its path (default: the one value [UnmatchedLabel],
// whatever the path). The path is chosen by the client: the first 64 distinct paths of served requests (a status below
// 400, of at most 256 bytes, repaired to UTF-8) get a value each and every other path is "other". The cost is a
// multiplication of the series: hosts x paths x methods x codes, up to 65 x 65 x 10 for the unrouted requests alone,
// and the 64 slots are first come first served, so a client can fill them with junk paths that a catch-all handler
// answered. Do not use it on a server on the internet unless that is wanted.
func WithUnmatchedPaths() Option {
	return func(c *config) error {
		c.paths = true

		return nil
	}
}
