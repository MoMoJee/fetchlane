package baidu

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"io"
	"testing"
	"testing/iotest"
)

func TestBodyBlockPartialAndRetry(t *testing.T) {
	for _, n := range []int{0, 11, 256 << 10, 256<<10 + 1, 700000} {
		data := bytes.Repeat([]byte{37}, n)
		var output bytes.Buffer
		got := sha256.New()
		seen := 0
		writer := observedWriter{Writer: &output, onWrite: func(n int) { seen += n }}
		src := io.MultiReader(bytes.NewReader(data), iotest.ErrReader(io.ErrUnexpectedEOF))
		count, err := copyRangeBody(writer, src, got, int64(n+9))
		sum := sha256.Sum256(data)
		if !errors.Is(err, io.ErrUnexpectedEOF) || count != int64(n) || seen != n || !bytes.Equal(output.Bytes(), data) || !bytes.Equal(got.Sum(nil), sum[:]) {
			t.Errorf("prefix %d: %d %d %v", n, count, seen, err)
		}
	}
}
