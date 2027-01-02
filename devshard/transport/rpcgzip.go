package transport

import (
	"compress/gzip"
	"errors"
	"io"
	"math"

	"connectrpc.com/connect"
)

var errGzipInflateCap = errors.New("gzip inflate cap")

type cappedGzipReader struct {
	z     gzip.Reader
	allow int64
	n     int64
}

func newCappedGzipReader(maxBytes int) *cappedGzipReader {
	allow := int64(maxBytes) + 1
	if maxBytes <= 0 {
		allow = math.MaxInt64
	}
	return &cappedGzipReader{allow: allow}
}

func (r *cappedGzipReader) Read(p []byte) (int, error) {
	if r.n >= r.allow {
		return 0, errGzipInflateCap
	}
	if remain := r.allow - r.n; int64(len(p)) > remain {
		p = p[:remain]
	}
	n, err := r.z.Read(p)
	r.n += int64(n)
	return n, err
}

func (r *cappedGzipReader) Close() error { return r.z.Close() }

func (r *cappedGzipReader) Reset(src io.Reader) error {
	r.n = 0
	return r.z.Reset(src)
}

func gzipReadCapConstructors(maxBytes int) (func() connect.Decompressor, func() connect.Compressor) {
	return func() connect.Decompressor { return newCappedGzipReader(maxBytes) },
		func() connect.Compressor { return gzip.NewWriter(io.Discard) }
}

// See devshard/docs/transport-streams.md, "Size caps".
func WithGzipReadCap(maxBytes int) connect.HandlerOption {
	dec, comp := gzipReadCapConstructors(maxBytes)
	return connect.WithCompression(gzipEncoding, dec, comp)
}

func withGzipReadCap(maxBytes int) connect.ClientOption {
	dec, comp := gzipReadCapConstructors(maxBytes)
	return connect.WithAcceptCompression(gzipEncoding, dec, comp)
}
