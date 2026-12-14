// Package logcapture is a concurrency-safe buffer for the log output of the code under test: a log handler writes to
// it from the goroutines of a server and the test reads what was written afterwards.
package logcapture

import (
	"bytes"
	"encoding/json"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// Buffer collects what is written to it. The zero value is ready to use and the methods are safe for concurrent use.
type Buffer struct {
	buf bytes.Buffer
	mu  sync.Mutex
}

// Write appends p.
func (b *Buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

// String returns everything written so far.
func (b *Buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// Lines decodes every non-empty line written so far as one JSON object (the output of [log/slog.JSONHandler]), in the
// order written. The test fails when a line is not a JSON object.
func (b *Buffer) Lines(tb testing.TB) []map[string]any {
	tb.Helper()

	var out []map[string]any

	for line := range bytes.SplitSeq(bytes.TrimSpace([]byte(b.String())), []byte("\n")) {
		if len(line) == 0 {
			continue
		}

		var record map[string]any
		require.NoError(tb, json.Unmarshal(line, &record))
		// A JSON null decodes without an error and leaves the map nil: it is not an object.
		require.NotNil(tb, record, "the log line %q is not a JSON object", line)

		out = append(out, record)
	}

	return out
}
