package logcapture_test

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/testhelpers/logcapture"
)

const keyMsg = "msg"

func TestBuffer_Lines(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		writes []string
		want   []map[string]any
	}{
		{name: "nothing written", want: nil},
		{
			name:   "one record per line, in the order written",
			writes: []string{"{\"msg\":\"a\"}\n", "{\"msg\":\"b\",\"n\":2}\n"},
			want:   []map[string]any{{keyMsg: "a"}, {keyMsg: "b", "n": float64(2)}},
		},
		{
			name:   "blank lines are skipped",
			writes: []string{"{\"msg\":\"a\"}\n\n\n{\"msg\":\"b\"}\n"},
			want:   []map[string]any{{keyMsg: "a"}, {keyMsg: "b"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var buf logcapture.Buffer

			for _, w := range tt.writes {
				n, err := buf.Write([]byte(w))
				require.NoError(t, err)
				assert.Len(t, w, n)
			}

			assert.Equal(t, tt.want, buf.Lines(t))
		})
	}
}

func TestBuffer_String(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		writers int
		want    int
	}{
		{name: "one writer", writers: 1, want: 1},
		{name: "concurrent writers lose nothing", writers: 32, want: 32},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var (
				buf logcapture.Buffer
				wg  sync.WaitGroup
			)

			for range tt.writers {
				wg.Go(func() {
					_, err := buf.Write([]byte("x"))
					assert.NoError(t, err)
				})
			}

			wg.Wait()

			assert.Len(t, buf.String(), tt.want)
		})
	}
}
