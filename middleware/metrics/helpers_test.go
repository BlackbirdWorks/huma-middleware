package metrics_test

import (
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

const (
	reqTotal = "requests_total"
	subReq   = "sub_requests_total"
	other    = "other"
)

// stepClock is a clock that moves one second each time it is read.
func stepClock() func() time.Time {
	now := time.Unix(1_700_000_000, 0)

	return func() time.Time {
		now = now.Add(time.Second)

		return now
	}
}

// serve runs the request through the handler on a recorder.
func serve(h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	return rec
}

// counts returns, for the family of the requests counter, the series as "code=..,host=..,method=..,url=.." with the
// number of requests of each.
func counts(t *testing.T, reg *prometheus.Registry, family string) map[string]int {
	t.Helper()

	families, err := reg.Gather()
	require.NoError(t, err)

	out := map[string]int{}

	for _, f := range families {
		if f.GetName() != family {
			continue
		}

		for _, m := range f.GetMetric() {
			labels := make([]string, 0, len(m.GetLabel()))
			for _, l := range m.GetLabel() {
				labels = append(labels, l.GetName()+"="+l.GetValue())
			}

			sort.Strings(labels)

			out[strings.Join(labels, ",")] = int(m.GetCounter().GetValue())
		}
	}

	return out
}

// histogram returns the sum and the count of the only series of a histogram family.
func histogram(t *testing.T, reg *prometheus.Registry, family string) (float64, uint64) {
	t.Helper()

	families, err := reg.Gather()
	require.NoError(t, err)

	for _, f := range families {
		if f.GetName() == family {
			require.Len(t, f.GetMetric(), 1)

			return f.GetMetric()[0].GetHistogram().GetSampleSum(), f.GetMetric()[0].GetHistogram().GetSampleCount()
		}
	}

	require.Failf(t, "family missing", "%s", family)

	return 0, 0
}
