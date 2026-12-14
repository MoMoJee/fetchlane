//go:build linux && amd64 && !purego && !noasm && gc

package rangehash

import (
	"crypto/fips140"
	"encoding/binary"
	"os"
	"sync"

	"golang.org/x/sys/cpu"
)

// MinIO sha256-simd v1.0.1 compression kernel, see LICENSE.minio.
// Each lane receives the same number of whole blocks. The caller owns the
// slices until the completion signal, even if the source request is cancelled.
//
//go:noescape
func sha256X16Avx512(digests *[512]byte, scratch *[512]byte, table *[512]uint64, mask []uint64, inputs [16][]byte)

const stripe = 256 << 10

var table [512]uint64
var masks [17][stripe / 64]uint64
var queue = make(chan *digest, 256)
var once sync.Once

func init() {
	enabled := cpu.X86.HasAVX2 && cpu.X86.HasAVX512 && cpu.X86.HasAVX512F &&
		cpu.X86.HasAVX512DQ && cpu.X86.HasAVX512BW && cpu.X86.HasAVX512VL
	if !enabled || fips140.Enabled() || os.Getenv("FETCHLANE_RANGE_SHA256") == "standard" {
		return
	}
	for i := range table {
		v := uint64(rounds[i/8])
		table[i] = v<<32 | v
	}
	for n := 1; n <= 16; n++ {
		for i := range masks[n] {
			masks[n][i] = 1<<n - 1
		}
	}
	newWriter = func() Writer {
		once.Do(func() { go serve() })
		return &digest{state: [8]uint32{0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a, 0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19}, done: make(chan struct{}, 1)}
	}
}

type digest struct {
	state [8]uint32
	total uint64
	buf   []byte
	input []byte
	done  chan struct{}
}

func (d *digest) push(p []byte) {
	d.input = p
	queue <- d
	<-d.done
	d.input = nil
}
func (d *digest) Write(p []byte) (int, error) {
	n := len(p)
	d.total += uint64(n)
	for len(p) > 0 {
		if len(d.buf) == 0 && len(p) >= stripe {
			d.push(p[:stripe])
			p = p[stripe:]
			continue
		}
		size := min(len(p), stripe-len(d.buf))
		d.buf = append(d.buf, p[:size]...)
		p = p[size:]
		if len(d.buf) == stripe {
			d.push(d.buf)
			d.buf = d.buf[:0]
		}
	}
	return n, nil
}
func (d *digest) Sum(prefix []byte) []byte {
	// Finalize a copy, leaving the live stream untouched.
	last := *d
	tail := make([]byte, (len(d.buf)+9+63)&^63)
	copy(tail, d.buf)
	tail[len(d.buf)] = 128
	binary.BigEndian.PutUint64(tail[len(tail)-8:], d.total*8)
	for len(tail) > 0 {
		n := min(stripe, len(tail))
		last.input = tail[:n]
		compress([]*digest{&last})
		tail = tail[n:]
	}
	for _, v := range last.state {
		prefix = binary.BigEndian.AppendUint32(prefix, v)
	}
	return prefix
}

// A single compressor drains whichever independent streams are ready. It
// never waits for a full group and sleeps when there are no requests.
func serve() {
	for first := range queue {
		batch := [16]*digest{first}
		n := 1
		for n < 16 && len(queue) > 0 {
			batch[n] = <-queue
			n++
		}
		compress(batch[:n])
		for i := 0; i < n; i++ {
			batch[i].done <- struct{}{}
			batch[i] = nil
		}
	}
}
func compress(batch []*digest) {
	var states, scratch [512]byte
	var data [16][]byte
	for i, d := range batch {
		data[i] = d.input
		for j, v := range d.state {
			binary.LittleEndian.PutUint32(states[64*j+4*i:], v)
		}
	}
	sha256X16Avx512(&states, &scratch, &table, masks[len(batch)][:len(data[0])/64], data)
	for i, d := range batch {
		for j := range d.state {
			d.state[j] = binary.LittleEndian.Uint32(states[64*j+4*i:])
		}
	}
}
