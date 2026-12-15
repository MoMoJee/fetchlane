package baidu

import (
	"context"
	"crypto/md5"
	"encoding/json"
	"fmt"
	"os"
	"testing"
)

func TestPrefixDigest(t *testing.T) {
	for _, mode := range []string{"ordered", "gap", "wrong", "cancel", "size", "resume", "no-digest"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			root, err := os.OpenRoot(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			buf := []byte("abcdefg")
			meta := file{ID: json.RawMessage("42"), Path: "/digest", Size: 7, MD5: fmt.Sprintf("%X", md5.Sum(buf))}
			if mode == "wrong" {
				meta.MD5 = fmt.Sprintf("%x", md5.Sum(nil))
			}
			if mode == "no-digest" {
				meta.MD5 = "invalid"
			}
			r, err := openRangeFile(ctx, root, meta, 3, func(int64) {})
			if err != nil {
				t.Fatal(err)
			}
			defer r.data.Close()
			if _, err := r.data.WriteAt(buf, 0); err != nil {
				t.Fatal(err)
			}
			if mode == "resume" {
				r.state.Parts[0] = "restored"
			}
			wait, stop := r.startDigest(ctx, meta)
			defer stop()
			if mode == "no-digest" && r.digestReady != nil {
				t.Fatal("unnecessary digest")
			}
			for _, i := range []int{2, 0, 1} {
				if mode == "gap" && i == 1 || mode == "resume" && i == 0 {
					continue
				}
				if err := r.commit(i, "receipt"); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "cancel" {
				cancel()
			}
			if mode == "size" {
				if err := r.data.Truncate(8); err != nil {
					t.Fatal(err)
				}
			}
			good := mode == "ordered" || mode == "resume" || mode == "no-digest"
			if err := wait(); (err == nil) != good {
				t.Fatal(mode, err)
			}
		})
	}
}
