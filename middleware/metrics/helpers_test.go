package metrics_test

import (
	"net/http"
	"net/http/httptest"
	"time"
)

const (
	reqTotal = "requests_total"
	subReq   = "sub_requests_total"
	other    = "other"
	items42  = "/items/42"
	abortURL = "/abort"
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
func serve(h http.Handler, req *http.Request) {
	h.ServeHTTP(httptest.NewRecorder(), req)
}
