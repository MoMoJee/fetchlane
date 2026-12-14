package rangehash

import (
	"crypto/sha256"
	"io"
)

// Writer accepts sequential bytes and returns a single SHA-256 digest.
type Writer interface {
	io.Writer
	Sum([]byte) []byte
}

// New selects a compatible streaming SHA-256 implementation at startup.
func New() Writer { return newWriter() }

var newWriter = func() Writer { return sha256.New() }

func Sum256(data []byte) [32]byte {
	h := New()
	h.Write(data)
	var result [32]byte
	h.Sum(result[:0])
	return result
}
