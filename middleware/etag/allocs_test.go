package etag_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/humatest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/internal/racedetect"
	"github.com/blackbirdworks/huma-middleware/middleware/etag"
)

// TestAllocs pins what the package allocates: the tag of a body is one allocation, the comparison none.
func TestAllocs(t *testing.T) { //nolint:paralleltest // AllocsPerRun panics in parallel tests
	if racedetect.Enabled {
		t.Skip("allocation counts mean nothing under the race detector; see task allocs")
	}

	body := []byte(`{"flags":{"a":1}}`)
	lines := []string{`"x", W/"y"`, tag}
	list := `"a", W/"b", ` + tag
	huge := hugeLines(tag)
	hostile := strings.Repeat(`"a"x, "b`, 1<<14) + `"a,b`

	// the handler of an operation that names its tag and answers 304 when the request holds it, run on one context
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/doc", http.NoBody)
	req.Header.Set("If-None-Match", tag)

	hctx := humatest.NewContext(&huma.Operation{OperationID: opID, Path: "/doc"}, req, httptest.NewRecorder())
	handler := func(c huma.Context) {
		if etag.Revalidate(c.Context(), tag) {
			c.SetStatus(http.StatusNotModified)

			return
		}

		c.SetStatus(http.StatusOK)
	}
	bare := testing.AllocsPerRun(100, func() { handler(hctx) })

	validator, err := etag.Validator()
	require.NoError(t, err)

	policy, err := etag.NewPolicy()
	require.NoError(t, err)

	tests := []struct {
		run  func()
		name string
		want float64
	}{
		// what the middleware adds on top of the same handler: the slot, its context, the derived huma context and the
		// value in the context of the request, and the visitor of the headers
		{
			name: "validator on top of the handler",
			run:  func() { validator(hctx, handler) },
			want: bare + 7,
		},
		{
			name: "serve on top of the handler",
			run:  func() { policy.Serve(hctx.Context(), hctx, handler) },
			want: bare + 7,
		},
		{name: "body tag", run: func() { _ = etag.BodyTag(body) }, want: 1},
		{name: "matches", run: func() { _ = etag.Matches(list, tag) }, want: 0},
		{name: "matches a hostile list", run: func() { _ = etag.Matches(hostile, tag) }, want: 0},
		{name: "matches any", run: func() { _ = etag.MatchesAny(lines, tag) }, want: 0},
		{name: "matches any, 1000 lines of 8 KB", run: func() { _ = etag.MatchesAny(huge, tag) }, want: 0},
		{
			name: "revalidate without the middleware",
			run:  func() { _ = etag.Revalidate(context.Background(), tag) },
			want: 0,
		},
	}
	for _, tt := range tests { //nolint:paralleltest // AllocsPerRun panics in parallel tests
		t.Run(tt.name, func(t *testing.T) {
			assert.InDelta(t, tt.want, testing.AllocsPerRun(100, tt.run), 0)
		})
	}
}
