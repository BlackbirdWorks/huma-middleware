package etag_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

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

	tests := []struct {
		run  func()
		name string
		want float64
	}{
		{name: "body tag", run: func() { _ = etag.BodyTag(body) }, want: 1},
		{name: "matches", run: func() { _ = etag.Matches(list, tag) }, want: 0},
		{name: "matches any", run: func() { _ = etag.MatchesAny(lines, tag) }, want: 0},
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
