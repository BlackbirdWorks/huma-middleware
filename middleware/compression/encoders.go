package compression

import (
	"compress/gzip"
	"io"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

// encoder is what the three libraries have in common.
type encoder interface {
	io.Writer
	Flush() error
	Close() error
	Reset(dst io.Writer)
}

// newEncoder returns a new encoder of an encoding at a level already validated by [New], writing to dst. It is
// never reused: nothing proves that a stream callback or a goroutine of the handler cannot still write to the
// response that owns it when the request ends, and an encoder given to the next request would then mix the bytes of
// two responses.
func newEncoder(enc Encoding, level int, dst io.Writer) encoder {
	switch enc {
	case Brotli:
		return brotli.NewWriterLevel(dst, level)
	case Zstd:
		// The options are valid constants; the error only reports invalid options.
		e, _ := zstd.NewWriter(dst,
			zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(level)),
			zstd.WithEncoderConcurrency(1),
			zstd.WithZeroFrames(true))

		return e
	default:
		// The level was validated by New, so there is no error.
		w, _ := gzip.NewWriterLevel(dst, level)

		return w
	}
}
