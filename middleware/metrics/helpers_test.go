package metrics_test

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"time"
)

const (
	reqTotal = "requests_total"
	subReq   = "sub_requests_total"
	other    = "other"
	items42  = "/items/42"
	abortURL = "/abort"
	item1    = "/items/1"
	// brewMethod is a method that no standard names.
	brewMethod = "BREW"
	nowhere    = "/nowhere"
	aExample   = "a.example"
	// the hosts the rows and the fuzz seeds spell.
	exampleHost  = "example.com"
	twoDots      = "example.com.."
	v6Host       = "[::1]"
	v6Port       = "[::1]:80"
	spaceHost    = "a b"
	nulHost      = "a\x00b"
	badUTF8Host  = "a\xffb"
	labelHost    = "host"
	labelURL     = "url"
	otherHostURL = `code="200",host="other",method="GET",url="/s"`
)

// stepClock is a clock that moves one second each time it is read.
func stepClock() func() time.Time { return stepClockBy(time.Second) }

// stepClockBy is a clock that moves by step each time it is read.
func stepClockBy(step time.Duration) func() time.Time {
	now := time.Unix(1_700_000_000, 0)

	return func() time.Time {
		now = now.Add(step)

		return now
	}
}

// atomicClock is a clock for requests that come at once: it moves one second each time it is read, by an atomic add.
func atomicClock() func() time.Time {
	var ticks atomic.Int64

	return func() time.Time { return time.Unix(1_700_000_000+ticks.Add(1), 0) }
}

// serve runs the request through the handler on a recorder.
func serve(h http.Handler, req *http.Request) {
	h.ServeHTTP(httptest.NewRecorder(), req)
}
