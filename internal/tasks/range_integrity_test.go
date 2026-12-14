package tasks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"hash/crc32"
	"testing"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
)

func TestFreshAndResumedRangeIntegrity(t *testing.T) {
	data := []byte("fresh bytes")
	sum := sha256.Sum256(data)
	crc := crc32.Checksum(data, crc32.MakeTable(crc32.Castagnoli))
	for _, check := range []*uint32{nil, &crc} {
		chunk := downloaders.RangeChunk{Length: int64(len(data)), SHA256: hex.EncodeToString(sum[:]), StagingCRC: check}
		if !validStagedRange(chunk, data) || validStagedRange(chunk, []byte("fresh byteS")) {
			t.Fatal("staging check")
		}
	}
}

func TestAdmissionRotationAndCancellation(t *testing.T) {
	q := writeAdmission{active: verifySlots, last: "a", bytes: writeQuantum - (16 << 20)}
	add := func(key string) *writeRequest {
		r := &writeRequest{key, 16 << 20, make(chan struct{})}
		q.pending = append(q.pending, r)
		return r
	}
	b, a := add("b"), add("a")
	add("a")
	for _, r := range []*writeRequest{a, b} {
		q.release()
		select {
		case <-r.ready:
		default:
			t.Fatalf("expected %s", r.attempt)
		}
	}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- q.acquire(ctx, "c", 1) }()
	stop()
	if <-done != context.Canceled || len(q.pending) != 1 || q.count() != verifySlots {
		t.Fatal("slot leak")
	}
}
func TestTransferAlignment(t *testing.T) {
	for _, n := range []int64{1, 4097, 256 << 10, 16<<20 - 1, 16 << 20, 32<<20 + 1} {
		m := alignedOutput(n)
		if m%(256<<10) != 0 || m < n || m-n >= 256<<10 {
			t.Fatal(n, m)
		}
	}
}
