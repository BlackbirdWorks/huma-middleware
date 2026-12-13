// Package promtest reads what a Prometheus registry gathered, in the plain forms a test compares: a map of series to
// counts, the sum and count of a histogram, and a sorted text dump of the whole registry.
package promtest

import (
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
)

// Counts returns the series of the counter family, each as its sorted "name=value" labels joined by commas, with the
// value of the counter. A family that does not exist gives an empty map.
func Counts(tb testing.TB, reg *prometheus.Registry, family string) map[string]int {
	tb.Helper()

	out := map[string]int{}

	for _, f := range gather(tb, reg) {
		if f.GetName() != family {
			continue
		}

		for _, m := range f.GetMetric() {
			out[labelSet(m, "=", ",")] = int(m.GetCounter().GetValue())
		}
	}

	return out
}

// CountsByLabel returns the values of the counter family added up by the value of one label: series that share the
// value of label are summed.
func CountsByLabel(tb testing.TB, reg *prometheus.Registry, family, label string) map[string]int {
	tb.Helper()

	out := map[string]int{}

	for _, f := range gather(tb, reg) {
		if f.GetName() != family {
			continue
		}

		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == label {
					out[l.GetValue()] += int(m.GetCounter().GetValue())
				}
			}
		}
	}

	return out
}

// Histogram returns the sum and the count of the only series of a histogram family. The test fails when the family
// is missing or has more than one series.
func Histogram(tb testing.TB, reg *prometheus.Registry, family string) (float64, uint64) {
	tb.Helper()

	var (
		sums   []float64
		counts []uint64
	)

	for _, f := range gather(tb, reg) {
		if f.GetName() != family {
			continue
		}

		for _, m := range f.GetMetric() {
			sums = append(sums, m.GetHistogram().GetSampleSum())
			counts = append(counts, m.GetHistogram().GetSampleCount())
		}
	}

	require.Len(tb, sums, 1, "the histogram family %q has one series", family)

	return sums[0], counts[0]
}

// Exposition dumps every family of the registry as sorted lines: a "# name TYPE help" line per family, and per series
// its quoted labels with the value of a counter, or the count, the sum (but for a family whose name has "duration":
// time depends on the clock) and the bucket bounds of a histogram.
func Exposition(tb testing.TB, reg *prometheus.Registry) string {
	tb.Helper()

	var lines []string

	for _, f := range gather(tb, reg) {
		lines = append(lines, "# "+f.GetName()+" "+f.GetType().String()+" "+f.GetHelp())

		for _, m := range f.GetMetric() {
			line := f.GetName() + "{" + labelSetQuoted(m) + "}"

			switch {
			case m.GetCounter() != nil:
				line += " value=" + strconv.FormatFloat(m.GetCounter().GetValue(), 'f', -1, 64)
			case m.GetHistogram() != nil:
				line += histogramText(f.GetName(), m.GetHistogram())
			}

			lines = append(lines, line)
		}
	}

	sort.Strings(lines)

	return strings.Join(lines, "\n") + "\n"
}

func histogramText(name string, h *dto.Histogram) string {
	text := " count=" + strconv.FormatUint(h.GetSampleCount(), 10)

	if !strings.Contains(name, "duration") {
		text += " sum=" + strconv.FormatFloat(h.GetSampleSum(), 'f', -1, 64)
	}

	bounds := make([]string, 0, len(h.GetBucket()))
	for _, b := range h.GetBucket() {
		bounds = append(bounds, strconv.FormatFloat(b.GetUpperBound(), 'g', -1, 64))
	}

	return text + " buckets=" + strings.Join(bounds, ",")
}

func gather(tb testing.TB, reg *prometheus.Registry) []*dto.MetricFamily {
	tb.Helper()

	families, err := reg.Gather()
	require.NoError(tb, err)

	return families
}

func labelSet(m *dto.Metric, equals, sep string) string {
	labels := make([]string, 0, len(m.GetLabel()))
	for _, l := range m.GetLabel() {
		labels = append(labels, l.GetName()+equals+l.GetValue())
	}

	sort.Strings(labels)

	return strings.Join(labels, sep)
}

func labelSetQuoted(m *dto.Metric) string {
	labels := make([]string, 0, len(m.GetLabel()))
	for _, l := range m.GetLabel() {
		labels = append(labels, l.GetName()+"="+strconv.Quote(l.GetValue()))
	}

	sort.Strings(labels)

	return strings.Join(labels, ",")
}
