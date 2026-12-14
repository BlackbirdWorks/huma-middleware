// Package fixtures holds the files that tests compare against (expected exposition text, expected log, span and metric
// dumps) and reads them from the binary through go:embed, so that a test does not depend on its working directory.
//
// The files are grouped by the area they belong to: "chain/" for the full middleware chain, "metrics/" for the
// Prometheus exposition. A name given to [Bytes] and [String] is the path below this directory, with slashes.
//
// The package is for tests only: a non-test file must not import it (internal/testrules checks it).
package fixtures

import (
	"embed"
	"testing"

	"github.com/stretchr/testify/require"
)

//go:embed chain metrics
var files embed.FS

// Bytes returns the content of the fixture file name ("metrics/prefixed_native_histograms.txt"). The test fails when
// the file does not exist.
func Bytes(tb testing.TB, name string) []byte {
	tb.Helper()

	data, err := files.ReadFile(name)
	require.NoError(tb, err, "fixture %q", name)

	return data
}

// String is [Bytes] as a string.
func String(tb testing.TB, name string) string {
	tb.Helper()

	return string(Bytes(tb, name))
}
