package logcapture_test

import (
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/testhelpers/logcapture"
)

const keyMsg = "msg"

// failRecorder is a [testing.TB] that records a failure instead of failing the test that runs the helper.
type failRecorder struct {
	testing.TB

	failed bool
}

func (f *failRecorder) Errorf(string, ...any) { f.failed = true }

func (f *failRecorder) FailNow() {
	f.failed = true
	runtime.Goexit()
}

// linesFail reports whether Lines fails the test for what was written.
func linesFail(t *testing.T, written string) bool {
	t.Helper()

	var buf logcapture.Buffer

	_, err := buf.Write([]byte(written))
	require.NoError(t, err)

	rec := &failRecorder{TB: t}
	done := make(chan struct{})

	go func() {
		defer close(done)

		buf.Lines(rec)
	}()

	<-done

	return rec.failed
}

func TestBuffer_Lines(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		writes   []string
		want     []map[string]any
		wantFail bool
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
		{name: "null is not an object", writes: []string{"null\n"}, wantFail: true},
		{name: "null after a record", writes: []string{"{\"msg\":\"a\"}\nnull\n"}, wantFail: true},
		{name: "an array is not an object", writes: []string{"[1]\n"}, wantFail: true},
		{name: "a string is not an object", writes: []string{"\"x\"\n"}, wantFail: true},
		{name: "text is not json", writes: []string{"plain text\n"}, wantFail: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if tt.wantFail {
				assert.True(t, linesFail(t, strings.Join(tt.writes, "")))

				return
			}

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
