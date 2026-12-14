package etag_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/etag"
)

// BenchmarkMatchesAny is the common path of a request: one line with one tag. It allocates nothing.
func BenchmarkMatchesAny(b *testing.B) {
	lines := []string{tag}

	b.ReportAllocs()

	var matched bool

	for range b.N {
		matched = etag.MatchesAny(lines, tag)
	}

	require.True(b, matched, "the tag did not match")
}

// BenchmarkBodyTag is the tag of a 60 KB body: the SHA-1 of it and one allocation for the tag.
func BenchmarkBodyTag(b *testing.B) {
	body := bytes.Repeat([]byte("0123456789abcdef"), 4<<10)

	b.ReportAllocs()

	var got string

	for range b.N {
		got = etag.BodyTag(body)
	}

	require.NotEmpty(b, got)
}
