package fixtures_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/blackbirdworks/huma-middleware/testhelpers/fixtures"
)

func TestBytes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		file string
		want string
	}{
		{
			name: "metrics exposition",
			file: "metrics/prefixed_native_histograms.txt",
			want: "# service_request_duration_seconds HISTOGRAM",
		},
		{name: "chain dump", file: "chain/always.golden", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := fixtures.Bytes(t, tt.file)

			assert.NotEmpty(t, got)
			assert.Contains(t, string(got), tt.want)
		})
	}
}

func TestString(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		file string
	}{
		{name: "same content as Bytes", file: "metrics/prefixed_native_histograms.txt"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, string(fixtures.Bytes(t, tt.file)), fixtures.String(t, tt.file))
		})
	}
}
