package baidu

import (
	"bytes"
	"context"
	"io"
	"sync"
	"testing"
	"time"
)

func TestSharedBandwidth(t *testing.T) {
	var b bandwidth
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src := bytes.NewReader(nil)
	if b.reader(ctx, src) != src {
		t.Fatal("unlimited")
	}
	b.rate = 1000000
	var wg sync.WaitGroup
	start := time.Now()
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			data := bytes.Repeat([]byte("a"), 50000)
			got, e := io.ReadAll(b.reader(ctx, bytes.NewReader(data)))
			if e != nil || !bytes.Equal(got, data) {
				t.Error("data mismatch")
			}
		}()
	}
	wg.Wait()
	if time.Since(start) < 195*time.Millisecond {
		t.Fatal("shared budget exceeded")
	}
	cancel()
	if _, e := b.reader(ctx, src).Read(make([]byte, 1)); e != context.Canceled {
		t.Fatal(e)
	}
}
