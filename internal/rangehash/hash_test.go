package rangehash

import (
	"bytes"
	"crypto/sha256"
	"math/rand/v2"
	"sync"
	"testing"
)

func TestConcurrent(t *testing.T) {
	var wg sync.WaitGroup
	for i := range 64 {
		wg.Go(func() {
			r := rand.New(rand.NewPCG(uint64(i), 2))
			for _, n := range []int{0, 1, 55, 56, 63, 64, 65, 262143, 262144, 262145, 524288 + i, 1048576 + i} {
				b := make([]byte, n)
				for j := range b {
					b[j] = byte(r.Uint32())
				}
				want := sha256.Sum256(b)
				if Sum256(b) != want {
					t.Errorf("sum lane %d length %d", i, n)
					return
				}
				h := New()
				for len(b) > 0 {
					n := min(len(b), r.IntN(45000)+1)
					h.Write(b[:n])
					b = b[n:]
				}
				if !bytes.Equal(h.Sum(nil), want[:]) || !bytes.Equal(h.Sum(nil), want[:]) {
					t.Error("stream", i, n)
					return
				}
			}
		})
	}
	wg.Wait()
}
