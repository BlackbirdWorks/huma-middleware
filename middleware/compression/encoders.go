package compression

import (
	"compress/gzip"
	"io"
	"sync"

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

// poolKey is what an encoder is made for: it is only ever reused for the same encoding at the same level.
type poolKey struct {
	enc   Encoding
	level int
}

// encoderStore keeps the encoders that are free, which are large (1 to 2 MB) and slow to make. The real store is
// [poolStore]; tests inject their own, so that reuse is tested without a [sync.Pool], which may drop what it holds.
//
// Why no one can use an encoder after it is given back:
//
//  1. An encoder is private to the response that took it: no handler, callback or framework object ever holds one.
//  2. The only way to it is [response.enc], read only with the lock of the response held.
//  3. finish, with that lock, closes the encoder, sets enc to nil and the state to finished, and only then gives
//     the encoder back, so a write that was running is done, and a later one finds the state and returns an error.
//  4. Before it is given back it is reset to write to [io.Discard]: it holds no writer and no byte of the stream.
//  5. After a panic, a write error, a failed flush or a failed close it is dropped, not given back.
type encoderStore interface {
	// get returns an encoder for the key writing to dst: a free one, reset to dst, or a new one.
	get(key poolKey, dst io.Writer) encoder
	// put gives back an encoder that was closed and reset; the caller holds no reference to it afterwards.
	put(key poolKey, e encoder)
}

// poolStore is the encoderStore of the middleware: one [sync.Pool] for each encoding and level it can use.
type poolStore struct {
	pools map[poolKey]*sync.Pool
}

// newPoolStore returns the store for every encoding and level the compressor can negotiate.
func newPoolStore(c *compressor) *poolStore {
	s := &poolStore{pools: map[poolKey]*sync.Pool{}}
	add := func(set *settings) {
		for _, e := range set.pref {
			s.pools[poolKey{e, set.levels.of(e)}] = &sync.Pool{}
		}
	}
	add(c.def)
	for _, set := range c.exact {
		add(set)
	}
	for _, p := range c.suffixes {
		add(p.s)
	}
	for _, p := range c.wildcards {
		add(p.s)
	}

	return s
}

func (s *poolStore) get(key poolKey, dst io.Writer) encoder {
	e, ok := s.pools[key].Get().(encoder)
	if !ok {
		return newEncoder(key, dst)
	}
	e.Reset(dst)

	return e
}

func (s *poolStore) put(key poolKey, e encoder) { s.pools[key].Put(e) }

// newEncoder returns a new encoder for the key, writing to dst. The level was validated by [New].
func newEncoder(key poolKey, dst io.Writer) encoder {
	switch key.enc {
	case Brotli:
		return brotli.NewWriterLevel(dst, key.level)
	case Zstd:
		// The options are valid constants; the error only reports invalid options.
		e, _ := zstd.NewWriter(dst,
			zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(key.level)),
			zstd.WithEncoderConcurrency(1),
			zstd.WithZeroFrames(true))

		return e
	default:
		w, _ := gzip.NewWriterLevel(dst, key.level)

		return w
	}
}
